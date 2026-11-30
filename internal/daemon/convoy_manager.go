package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	beadsdk "github.com/steveyegge/beads"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/convoy"
	"github.com/steveyegge/gastown/internal/util"
)

const (
	defaultStrandedScanInterval = 30 * time.Second
	// eventPollInterval was 5s but at that rate the convoy alone created a
	// 7-DB connection burst every 5 seconds against the central Dolt server
	// (one MySQL session per beads store), each paying full
	// parse+plan+analyze overhead. Bumped to 30s to reduce baseline
	// connection churn; close-event detection is still well within the
	// human-perceptible window for downstream sling/refinery handoff.
	eventPollInterval   = 30 * time.Second
	eventPollMaxBackoff = 5 * time.Minute
	// Beads lifecycle events use CURRENT_TIMESTAMP in Dolt, which is second
	// precision. Poll with a 1s overlap so transitions that happen in the same
	// second as the previous high-water mark are still visible next cycle.
	eventPollLookback = 1 * time.Second

	// eventPollSeedWindow bounds the first-ever poll of a store (no high-water
	// mark yet) to events from the last 24h, instead of fetching the entire
	// events table since epoch. The seed poll is warm-up only — it discards
	// whatever it fetches and just advances the high-water mark — so bounding
	// it loses nothing but avoids scanning tables that have grown past the
	// query timeout (see gt-lurb: a 114K-row hq scan took 16.4s warm against
	// a 10s pool ReadTimeout).
	eventPollSeedWindow = 24 * time.Hour

	// maxSeedPollFailures bounds how many consecutive poll failures a store
	// tolerates before the give-up escape considers moving its seed point.
	// Without this, a store whose query window volume alone exceeds the pool
	// ReadTimeout (the gt-lurb symptom) retries the same unservable query
	// forever and its close detection never comes online.
	maxSeedPollFailures = 5

	// minOversizedQueryWindow is the smallest query window the give-up escape
	// treats as plausibly oversized. Halving the window only helps when the
	// failure is caused by result volume; a timeout on a window smaller than
	// this (half the seed window that gt-lurb established as unservable) is
	// far more likely a wedged or unreachable server, and narrowing then
	// would discard post-startup closes without making any future query more
	// servable.
	minOversizedQueryWindow = eventPollSeedWindow / 2

	// eventPollClockSkewTolerance bounds how far ahead of the daemon host's
	// clock an event's CreatedAt may be before it's treated as future-dated
	// (clock skew or a corrupted row) rather than legitimate. Without this,
	// a store clock even a few seconds ahead of the daemon host would have
	// every event ignored for HWM purposes, permanently parking that
	// store's polling.
	eventPollClockSkewTolerance = 30 * time.Second

	// convoyGracePeriod is how long after creation a convoy is immune from
	// auto-close. This prevents a race where the daemon's stranded scan
	// fires before the sling's bd dep add is visible in Dolt. See GH#2303.
	convoyGracePeriod = 5 * time.Minute
)

// strandedConvoyInfo matches the JSON output of `gt convoy stranded --json`.
type strandedConvoyInfo struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	TrackedCount int       `json:"tracked_count"`
	ReadyCount   int       `json:"ready_count"`
	ReadyIssues  []string  `json:"ready_issues"`
	CreatedAt    time.Time `json:"created_at"`
	BaseBranch   string    `json:"base_branch,omitempty"`
}

// ConvoyManager monitors beads events for issue closes and periodically scans for stranded convoys.
// It handles both event-driven completion checks (via convoy.CheckConvoysForIssue) and periodic
// stranded convoy feeding/cleanup.
//
// Event polling watches ALL beads stores (town-level hq + per-rig) so that close events from
// any rig are detected. Convoys live in the hq store, so convoy lookups always use hqStore.
// Parked rigs are skipped during event polling.
type ConvoyManager struct {
	townRoot     string
	scanInterval time.Duration
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	logger       func(format string, args ...interface{})

	// stores maps store names to beads stores for event polling.
	// Key "hq" is the town-level store (used for convoy lookups).
	// Other keys are rig names (e.g., "gastown", "beads", "shippercrm").
	// Populated lazily via openStores if nil at startup (e.g., Dolt not ready).
	// Protected by storesMu.
	stores   map[string]beadsdk.Storage
	storesMu sync.Mutex

	// openStores is called lazily to open beads stores when stores is nil.
	// This handles the case where Dolt isn't ready at daemon startup.
	// Once stores are successfully opened, this is not called again.
	// May be nil to disable lazy opening (stores must be provided upfront).
	openStores func() map[string]beadsdk.Storage

	// isRigParked reports whether a rig is currently parked/docked.
	// Parked rigs are skipped during event polling. May be nil (never parked).
	isRigParked func(string) bool

	gtPath string

	// started guards against double-call of Start() which would spawn duplicate goroutines.
	started atomic.Bool

	// recoveryMode is set true when an event-poll failure is detected (indicating
	// Dolt is down). While set, runStrandedScan uses a shorter 5s interval so it
	// retries quickly once Dolt comes back. Cleared after the first successful scan.
	recoveryMode atomic.Bool

	// scanMu serializes calls to scan() from runStrandedScan, runStartupSweep,
	// and the Dolt recovery callback. Without this, concurrent scans can spawn
	// duplicate convoy checks for the same stranded convoy.
	scanMu sync.Mutex

	// lastStrandedWarnings is the stderr of the previous successful stranded
	// scan, so an unchanged warning is logged once and not on every scan.
	// Guarded by scanMu.
	lastStrandedWarnings string

	// lastEventIDs tracks per-store high-water marks for event polling.
	// Key matches stores map keys ("hq", "gastown", etc.).
	lastEventIDs sync.Map // map[string]time.Time

	// seededStores tracks, per store, whether that store's first poll cycle
	// has completed successfully (warm-up). A store's first cycle advances
	// its high-water mark without processing events, preventing a burst of
	// historical event replay on daemon restart. This is per-store (not a
	// single global flag) because stores seed independently: a slow/large
	// store (e.g. hq, gt-lurb) may still be failing its seed poll after
	// smaller stores have already succeeded theirs. A global flag would flip
	// to "seeded" from the fast stores while the slow store was still
	// warming up, so when the slow store's poll finally succeeded its entire
	// backlog would be processed as if new.
	seededStores sync.Map // map[string]bool

	// processedCloses tracks issue IDs whose current closed state has already
	// been processed. This prevents duplicate convoy checks when the same close
	// event is seen from multiple stores or across poll cycles where high-water
	// marks don't perfectly deduplicate (e.g., event replication). The entry is
	// cleared when the issue is reopened so a later close is processed again.
	// See GH #1798.
	processedCloses sync.Map // map[string]bool

	// processedLifecycleEvents tracks close/reopen event IDs that have already
	// been handled. This allows the 1s overlap window above without replaying
	// the same lifecycle events on every poll.
	processedLifecycleEvents sync.Map // map[string]bool

	// seedFailures tracks, per store, consecutive poll failures. Reset to
	// zero on any successful poll. See maxSeedPollFailures.
	seedFailures sync.Map // map[string]int

	// startedAt is when this ConvoyManager was constructed. It floors what a
	// store's warm-up (seed) cycle may discard: events created before
	// startedAt are pre-existing history and are safe to skip, but events
	// created at or after startedAt happened while the daemon was already up
	// and must not be silently dropped just because this store's own first
	// poll cycle came late (e.g. it was hitting the seed query timeout while
	// other stores seeded quickly). See gt-lurb.
	//
	// Truncated to whole seconds because beads/Dolt event CreatedAt is
	// second-precision (CURRENT_TIMESTAMP); comparing an untruncated
	// wall-clock time.Now() against a second-truncated DB value could
	// classify an event as pre-existing history even though it happened
	// after the daemon started, just because it landed in the same wall
	// second as startup.
	startedAt time.Time
}

// NewConvoyManager creates a new convoy manager.
// scanInterval controls the periodic stranded scan; 0 uses default (30s).
// stores maps store names ("hq", rig names) to beads stores for event polling.
// nil stores disables event-driven convoy checks (stranded scan still runs),
// unless openStores is provided for lazy initialization.
// openStores is called lazily if stores is nil (e.g., Dolt not ready at startup).
// isRigParked reports whether a rig should be skipped during polling (nil = never parked).
// gtPath is the resolved path to the gt binary for subprocess calls.
func NewConvoyManager(townRoot string, logger func(format string, args ...interface{}), gtPath string, scanInterval time.Duration, stores map[string]beadsdk.Storage, openStores func() map[string]beadsdk.Storage, isRigParked func(string) bool) *ConvoyManager {
	if scanInterval <= 0 {
		scanInterval = defaultStrandedScanInterval
	}
	if isRigParked == nil {
		isRigParked = func(string) bool { return false }
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &ConvoyManager{
		townRoot:     townRoot,
		scanInterval: scanInterval,
		ctx:          ctx,
		cancel:       cancel,
		logger:       logger,
		stores:       stores,
		openStores:   openStores,
		isRigParked:  isRigParked,
		gtPath:       gtPath,
		startedAt:    time.Now().UTC().Truncate(time.Second),
	}
}

// Start begins the convoy manager goroutines (event poll + stranded scan).
// It is safe to call multiple times; subsequent calls are no-ops.
func (m *ConvoyManager) Start() error {
	if !m.started.CompareAndSwap(false, true) {
		m.logger("Convoy: Start() already called, ignoring duplicate")
		return nil
	}
	m.wg.Add(2)
	go m.runEventPoll()
	go m.runStrandedScan()
	// Run a one-shot sweep to catch convoys that completed during any previous
	// outage or while the daemon was stopped.
	go m.runStartupSweep()
	return nil
}

// Stop gracefully stops the convoy manager and closes any beads stores it owns.
func (m *ConvoyManager) Stop() {
	m.cancel()
	m.wg.Wait()

	// Close stores (whether eagerly passed or lazily opened)
	m.storesMu.Lock()
	stores := m.stores
	m.stores = nil
	m.storesMu.Unlock()
	for name, store := range stores {
		if store != nil {
			if err := store.Close(); err != nil {
				m.logger("Convoy: error closing beads store (%s): %v", name, err)
			} else {
				m.logger("Convoy: closed beads store (%s)", name)
			}
		}
	}
}

// runEventPoll polls GetAllEventsSince every 5s and processes close events.
// If stores aren't available at startup (e.g., Dolt not ready), retries
// lazily via the openStores callback until stores become available.
func (m *ConvoyManager) runEventPoll() {
	defer m.wg.Done()

	m.storesMu.Lock()
	hasStores := len(m.stores) > 0
	hasOpener := m.openStores != nil
	m.storesMu.Unlock()

	if !hasStores && !hasOpener {
		m.logger("Convoy: no beads stores and no opener, event polling disabled")
		return
	}

	currentInterval := eventPollInterval
	ticker := time.NewTicker(currentInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.storesMu.Lock()
			// Lazy store initialization: retry if stores not yet available
			if len(m.stores) == 0 {
				if m.openStores != nil {
					m.stores = m.openStores()
				}
				if len(m.stores) == 0 {
					m.storesMu.Unlock()
					continue // still not ready, try next tick
				}
			}
			// Take a snapshot of stores for this tick to avoid holding the
			// lock across potentially slow network/Dolt calls.
			snapshot := make(map[string]beadsdk.Storage, len(m.stores))
			for k, v := range m.stores {
				snapshot[k] = v
			}
			m.storesMu.Unlock()

			hadError := m.pollStoresSnapshot(snapshot)
			// Exponential backoff on consecutive errors to avoid hammering
			// a recovering Dolt server. Reset on success. (GH#2686)
			if hadError {
				newInterval := currentInterval * 2
				if newInterval > eventPollMaxBackoff {
					newInterval = eventPollMaxBackoff
				}
				if newInterval != currentInterval {
					currentInterval = newInterval
					ticker.Reset(currentInterval)
					m.logger("Convoy: poll backoff → %s", currentInterval)
				}
			} else if currentInterval != eventPollInterval {
				currentInterval = eventPollInterval
				ticker.Reset(currentInterval)
				m.logger("Convoy: poll recovered, interval reset to %s", currentInterval)
			}
		}
	}
}

// pollStoresSnapshot polls events from all non-parked stores in the snapshot.
// The first call is a warm-up: it advances high-water marks without
// processing events, preventing a burst of historical replay on restart.
// A per-cycle seen set deduplicates close events across stores so each
// issueID is processed at most once per poll cycle.
// Returns true if any store poll encountered an error.
func (m *ConvoyManager) pollStoresSnapshot(stores map[string]beadsdk.Storage) bool {
	seen := make(map[string]bool)
	hadError := false
	for name, store := range stores {
		if name != "hq" && m.isRigParked(name) {
			continue
		}
		if err := m.pollStore(name, store, stores, seen); err != nil {
			hadError = true
		}
	}
	return hadError
}

// pollStore fetches new events from a single store and processes close events.
// Convoy lookups always use the hq store since convoys are hq-* prefixed.
// The stores snapshot is passed to avoid accessing m.stores without the lock.
// The seen set deduplicates issueIDs across stores within a poll cycle.
// Returns an error if the poll failed (used by caller for backoff decisions).
func (m *ConvoyManager) pollStore(name string, store beadsdk.Storage, stores map[string]beadsdk.Storage, seen map[string]bool) error {
	// Load per-store high-water mark. Absence means this store has never been
	// polled: it's a seed poll. Querying since epoch on a seed poll can fetch
	// an entire multi-year events table (gt-lurb: 114K rows, 16.4s against a
	// 10s pool ReadTimeout), so seed polls are clamped to a bounded recent
	// window instead — the seed poll discards whatever it fetches anyway
	// (see the warm-up block below), so nothing is lost by not going back to
	// epoch.
	hwVal, hasHW := m.lastEventIDs.Load(name)
	isSeedPoll := !hasHW
	var highWater, querySince time.Time
	if isSeedPoll {
		highWater = time.Now().UTC().Add(-eventPollSeedWindow)
		querySince = highWater
	} else {
		highWater = hwVal.(time.Time)
		querySince = highWater.Add(-eventPollLookback)
		// Default to Unix epoch (not zero time) because Go's zero time.Time
		// (0001-01-01) causes Dolt's SQL driver to produce +Inf when
		// converting to a float parameter, triggering "Error 1366: +Inf is
		// not a valid value for double". Unix epoch is safe for all SQL
		// backends.
		if querySince.Before(time.Unix(0, 0).UTC()) {
			querySince = time.Unix(0, 0).UTC()
		}
	}

	events, err := store.GetAllEventsSince(m.ctx, querySince)
	if err != nil {
		if isInfNaNError(err) {
			// A corrupted row in the events table has +Inf/-Inf/NaN stored in a
			// double column (e.g. created_at serialized from Go's zero time.Time).
			// Advance the high-water mark to now so future polls skip past the
			// bad row entirely. Events before now are missed, but the stranded
			// convoy scanner will catch any completions that were lost.
			// Mark the store seeded here too: advancing the HWM to now IS a seed
			// (the store now has a high-water mark, same as a successful seed
			// poll), so the *next* successful poll must take the normal
			// processing path rather than re-entering warm-up and discarding a
			// fresh interval of events.
			now := time.Now().UTC()
			m.lastEventIDs.Store(name, now)
			m.seededStores.Store(name, true)
			m.seedFailures.Delete(name)
			m.logger("Convoy: event poll (%s): +Inf/NaN row detected, advancing HWM to %s to skip corrupt data", name, now.Format(time.RFC3339))
			return nil
		}
		failCount := 1
		if v, ok := m.seedFailures.Load(name); ok {
			failCount = v.(int) + 1
		}
		m.seedFailures.Store(name, failCount)
		if failCount >= maxSeedPollFailures {
			// After maxSeedPollFailures consecutive failures, give up on the
			// current query window ONLY when the evidence points at the query
			// itself being unservable (the gt-lurb symptom: result volume
			// alone exceeds the pool ReadTimeout). Retrying such a query
			// forever would leave this store's close detection dark
			// indefinitely. A plain outage — connection refused, or a timeout
			// on a window too small to be oversized (a wedged server) — is
			// deliberately NOT a give-up: moving the seed point then would
			// discard post-startup closes without making any future query
			// more servable, and runEventPoll's exponential backoff already
			// sheds load until the same window can be retried.
			now := time.Now().UTC()
			var seedFrom time.Time
			giveUp := false
			switch {
			case isSeedPoll:
				// The bounded seed query keeps failing. Seed at the manager's
				// own startedAt rather than wall-clock now: seeding at "now"
				// would silently discard every close between daemon startup
				// and this point, while everything before startedAt would
				// have been discarded by warm-up anyway, so this escape is
				// lossless. It also fires on any error kind: the resulting
				// post-startup window is strictly smaller than the seed
				// window, so it can only improve servability.
				seedFrom = m.startedAt
				giveUp = true
			case isTimeoutError(err) && now.Sub(highWater) >= minOversizedQueryWindow:
				// A timeout on an already-large window: plausibly the query
				// itself is too big (gt-lurb reached from a post-give-up or
				// warm store whose window grew during an outage). Querying
				// the same start point forever never produces a servable
				// query, so halve the remaining gap to now — each re-fire
				// narrows the window until it becomes small enough to
				// succeed, trading a bounded, logged loss for the store's
				// close detection actually coming online.
				seedFrom = highWater.Add(now.Sub(highWater) / 2)
				giveUp = true
			}
			if giveUp {
				if floor := now.Add(-eventPollSeedWindow); seedFrom.Before(floor) {
					seedFrom = floor
				}
				m.lastEventIDs.Store(name, seedFrom)
				// Re-enter warm-up on the next successful poll: give-up leaves
				// a backlog behind the new seed point, and the warm-up block
				// below is where the startedAt floor, the backlog size log,
				// and the Dolt-unhealthy deferral live. For an already-warm
				// store startedAt precedes the whole clamped window, so the
				// floor discards nothing extra.
				m.seededStores.Delete(name)
				m.seedFailures.Delete(name)
				m.logger("Convoy: event poll (%s): poll failed %d consecutive times, giving up on backfill and seeding at %s: %v", name, failCount, seedFrom.Format(time.RFC3339), err)
				m.recoveryMode.Store(true)
				return err
			}
		}
		m.logger("Convoy: event poll error (%s): %v", name, err)
		// Signal recovery mode so the stranded scan shortens its interval and
		// retries quickly once Dolt comes back.
		m.recoveryMode.Store(true)
		return err
	}
	m.seedFailures.Delete(name)

	// Advance high-water mark from all events, but never past this poll's own
	// wall clock (plus a small skew tolerance): a future-dated CreatedAt
	// (clock skew, or a single bad row) must not be trusted to set the HWM,
	// mirroring the distrust partitionByStartedAt below applies to the same
	// field. Trusting it would park this store's polling — every later poll
	// queries since HWM-1s, matches nothing, and close detection goes dark
	// until restart — which is worse than the one-cycle replay this guard
	// trades away. The skew tolerance keeps a store clock a few seconds
	// ahead of the daemon host from tripping this guard on every event.
	now := time.Now().UTC()
	skewedNow := now.Add(eventPollClockSkewTolerance)
	loggedFutureDated := false
	for _, e := range events {
		if e.CreatedAt.After(skewedNow) {
			if !loggedFutureDated {
				m.logger("Convoy: event poll (%s): future-dated CreatedAt on event %s (%s), ignoring for high-water mark", name, e.ID, e.CreatedAt.Format(time.RFC3339))
				loggedFutureDated = true
			}
			continue
		}
		if e.CreatedAt.After(highWater) {
			highWater = e.CreatedAt
		}
	}

	// This store's first successful poll cycle is warm-up: pre-existing
	// history (events created before the daemon itself started) is discarded
	// rather than processed, preventing a replay storm on restart. Tracked
	// per store (not globally) so a store that is still failing its seed poll
	// (e.g. a large store hitting the query timeout) gets its own warm-up
	// cycle once it finally succeeds, instead of being treated as
	// already-seeded because other stores succeeded first.
	//
	// Events created at or after startedAt are NOT discarded here — they
	// happened while the daemon was already up, so a store that seeds late
	// (this same warm-up cycle, just delayed) must still process them
	// normally below rather than losing them permanently. Without this floor,
	// a store whose seed poll keeps timing out drops its entire outage
	// backlog, including FireCrossRigDepNotifications for closes that
	// happened after startup.
	//
	// The whole warm-up decision runs BEFORE the high-water mark is advanced
	// or the store marked seeded, so deferring below leaves both untouched
	// and the next poll re-fetches the same window.
	if _, alreadySeeded := m.seededStores.Load(name); !alreadySeeded {
		var preExisting []*beadsdk.Event
		events, preExisting = partitionByStartedAt(events, m.startedAt, skewedNow)
		if len(events) > 0 && IsDoltUnhealthy(m.townRoot) {
			// Dolt is currently flagged unhealthy: running this backlog
			// inline (GetDependentsWithMetadata plus, per close, a convoy
			// check subprocess and cross-rig notifications, serially on this
			// goroutine) would pile more load onto a degraded server right
			// when it needs headroom to recover — the same death spiral
			// scan() already backs off from via this same signal. Defer the
			// whole cycle: return without advancing the high-water mark or
			// marking the store seeded, so the next healthy poll re-fetches
			// and processes this same window instead of the backlog being
			// dropped forever (FireCrossRigDepNotifications has no other
			// caller, so nothing else would ever fire those notifications).
			m.logger("Convoy: event poll (%s): Dolt unhealthy — deferring %d late warm-up event(s) until Dolt recovers", name, len(events))
			return nil
		}
		for _, e := range preExisting {
			if e.ID == "" {
				continue
			}
			if isCloseEvent(e) || isReopenEvent(e) {
				m.processedLifecycleEvents.Store(e.ID, true)
			}
		}
		m.seededStores.Store(name, true)
		// Fall through: any events at/after startedAt are processed normally
		// below, same as a store that was already seeded. If this store's
		// seed poll kept failing (e.g. a Dolt outage spanning startup), that
		// fall-through set can be large and every close in it is processed
		// inline on this goroutine — log its size so a resulting nudge/sling
		// burst is attributable to a late warm-up instead of unexplained.
		if len(events) > 0 {
			m.logger("Convoy: event poll (%s): late warm-up processing %d event(s) from startup backlog", name, len(events))
		}
	}
	m.lastEventIDs.Store(name, highWater)

	// Use hq store for convoy lookups (convoys are hq-* prefixed)
	hqStore := stores["hq"]
	if hqStore == nil {
		m.logger("Convoy: hq store unavailable, skipping convoy lookups for %s events", name)
		return nil
	}

	for _, e := range events {
		issueID := e.IssueID
		if issueID == "" {
			continue
		}

		if isCloseEvent(e) || isReopenEvent(e) {
			if _, alreadyHandled := m.processedLifecycleEvents.LoadOrStore(e.ID, true); alreadyHandled {
				continue
			}
		}

		if isReopenEvent(e) {
			// Reopening starts a new close epoch for this issue. Clear both the
			// per-cycle and cross-cycle dedup so a later close is processed again.
			delete(seen, issueID)
			m.processedCloses.Delete(issueID)
			continue
		}

		if !isCloseEvent(e) {
			continue
		}

		// Deduplicate: skip if already processed this issueID in this poll cycle
		// (same close may appear in multiple stores or as multiple event types).
		// Reopen events clear this marker so close→reopen→close can be processed
		// twice even when all three events land in the same poll cycle.
		if seen[issueID] {
			continue
		}
		seen[issueID] = true

		// Cross-cycle dedup: skip if this issue's close was already processed
		// in a previous poll cycle. The same close event can appear from
		// multiple stores (replication) or across poll cycles when high-water
		// marks don't perfectly filter. See GH #1798.
		if _, alreadyProcessed := m.processedCloses.LoadOrStore(issueID, true); alreadyProcessed {
			continue
		}

		m.logger("Convoy: close detected: %s (from %s)", issueID, name)
		resolver := convoy.NewStoreResolver(m.townRoot, stores)
		convoy.CheckConvoysForIssue(m.ctx, hqStore, m.townRoot, issueID, "Convoy", m.logger, m.gtPath, m.isRigParked, resolver)
		convoy.FireCrossRigDepNotifications(m.ctx, issueID, m.townRoot, stores, m.logger)
	}
	return nil
}

// isInfNaNError reports whether err is a Dolt/SQL error about an invalid float
// value (+Inf, -Inf, NaN) in a double column. These errors arise when a
// corrupted row (e.g. created_at written from Go's zero time.Time via an old
// driver path) is encountered during a query. The caller should advance the
// high-water mark to skip past the offending row rather than entering
// permanent backoff.
func isInfNaNError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// Dolt wraps values in single quotes: "'+Inf' is not a valid value for 'double'"
	// Match both quoted and unquoted forms.
	return strings.Contains(msg, "+Inf is not a valid value") ||
		strings.Contains(msg, "'+Inf' is not a valid value") ||
		strings.Contains(msg, "-Inf is not a valid value") ||
		strings.Contains(msg, "'-Inf' is not a valid value") ||
		strings.Contains(msg, "NaN is not a valid value") ||
		strings.Contains(msg, "'NaN' is not a valid value")
}

// isTimeoutError reports whether err indicates a query/connection timeout or
// deadline, as opposed to a connectivity failure like connection refused
// during a Dolt outage. The seed-poll give-up path only narrows its seed
// point (halves the query window) for a timeout — that's the signal the
// query itself is too large. Any other error (e.g. Dolt simply unreachable)
// must not narrow the window, or an ordinary outage would silently discard
// part of the post-startup backlog the startedAt floor exists to preserve.
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "timed out") ||
		strings.Contains(msg, "deadline exceeded")
}

// partitionByStartedAt splits events into those created at or after cutoff
// and at or before now (returned first, for normal processing) and
// everything else (returned second, history to discard during warm-up).
// Events timestamped after now are treated as history too, not as
// legitimately post-startup: their CreatedAt comes from the store (DB clock
// or a corrupted row), not this process, so a clock skewed ahead of the
// daemon host — or a single future-dated row — must not be trusted to
// bypass the warm-up discard and replay the entire seed window as new.
func partitionByStartedAt(events []*beadsdk.Event, cutoff, now time.Time) (atOrAfter, before []*beadsdk.Event) {
	for _, e := range events {
		if e.CreatedAt.Before(cutoff) || e.CreatedAt.After(now) {
			before = append(before, e)
		} else {
			atOrAfter = append(atOrAfter, e)
		}
	}
	return atOrAfter, before
}

func isCloseEvent(e *beadsdk.Event) bool {
	if e == nil {
		return false
	}
	if e.EventType == beadsdk.EventClosed {
		return true
	}
	return e.EventType == beadsdk.EventStatusChanged &&
		e.NewValue != nil &&
		*e.NewValue == "closed"
}

func isReopenEvent(e *beadsdk.Event) bool {
	if e == nil {
		return false
	}
	if e.EventType == beadsdk.EventReopened {
		return true
	}
	return e.EventType == beadsdk.EventStatusChanged &&
		e.OldValue != nil &&
		*e.OldValue == "closed" &&
		(e.NewValue == nil || *e.NewValue != "closed")
}

// runStrandedScan is the periodic stranded convoy scan loop.
// During recovery mode (after Dolt poll errors) the interval shrinks to 5s
// so a successful scan fires promptly once Dolt comes back. Recovery mode is
// cleared after the first successful scan.
func (m *ConvoyManager) runStrandedScan() {
	defer m.wg.Done()

	ticker := time.NewTicker(m.scanInterval)
	defer ticker.Stop()

	// Run once immediately, then on interval
	m.scan()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			// While in recovery mode, shorten the next tick so we retry quickly
			// after a Dolt outage without waiting the full scan interval.
			if m.recoveryMode.Load() {
				ticker.Reset(5 * time.Second)
			} else {
				ticker.Reset(m.scanInterval)
			}
			m.scan()
		}
	}
}

// scan runs one stranded scan cycle: find stranded convoys, feed or close each.
// Serialized by scanMu to prevent concurrent scans from spawning duplicate checks.
func (m *ConvoyManager) scan() {
	m.scanMu.Lock()
	defer m.scanMu.Unlock()

	// Backpressure: skip the scan while Dolt is flagged unhealthy. Each scan
	// shells `gt convoy stranded` + a `gt convoy check` per convoy, all of
	// which run heavy `bd list` queries; piling them onto a degraded Dolt
	// deepens the outage (the convoy-check death-spiral). Skipping is safe:
	// clearUnhealthySignal fires onRecoveryFn when Dolt transitions back to
	// healthy, which triggers a fresh recovery sweep, so convoys skipped here
	// are picked up as soon as Dolt recovers.
	if IsDoltUnhealthy(m.townRoot) {
		// Clear recovery mode so the ticker backs off to the normal scanInterval
		// instead of polling every 5s while Dolt stays unhealthy — otherwise this
		// branch would re-stat the signal and re-log the skip every 5s, adding the
		// very load we're shedding. clearUnhealthySignal fires onRecoveryFn on the
		// unhealthy→healthy transition, so a prompt sweep still happens on recovery.
		m.recoveryMode.Store(false)
		m.logger("Convoy: Dolt unhealthy — skipping stranded scan (sweeps on recovery)")
		return
	}

	stranded, err := m.findStranded()
	if err != nil {
		m.logger("Convoy: stranded scan failed: %s", util.FirstLine(err.Error()))
		return
	}
	// Successful scan: clear recovery mode so the ticker returns to normal interval.
	m.recoveryMode.Store(false)

	for _, c := range stranded {
		select {
		case <-m.ctx.Done():
			return
		default:
		}

		if c.ReadyCount > 0 {
			m.feedFirstReady(c)
		} else if c.TrackedCount == 0 {
			// Empty convoy — but skip if it was just created (GH#2303).
			// The sling's bd dep add may not be visible in Dolt yet.
			if !c.CreatedAt.IsZero() && time.Since(c.CreatedAt) < convoyGracePeriod {
				m.logger("Convoy %s: empty but within grace period (created %s ago) — skipping", c.ID, time.Since(c.CreatedAt).Round(time.Second))
				continue
			}
			m.closeEmptyConvoy(c.ID)
		} else {
			// Tracked issues exist but none are ready. This could mean:
			// (a) all tracked issues are closed → convoy should auto-close
			// (b) issues are blocked/in-progress → needs agent review
			// Run convoy check to handle case (a); it's a no-op for (b).
			m.logger("Convoy %s: %d tracked issues, 0 ready — checking completion", c.ID, c.TrackedCount)
			m.checkConvoyCompletion(c.ID)
		}
	}
}

// findStranded runs `gt convoy stranded --json` and parses the output.
func (m *ConvoyManager) findStranded() ([]strandedConvoyInfo, error) {
	cmd := exec.CommandContext(m.ctx, m.gtPath, "convoy", "stranded", "--json")
	cmd.Dir = m.townRoot
	cmd.Env = bdReadOnlyRoutingEnv(m.townRoot)
	util.SetProcessGroup(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s", util.FirstLine(stderr.String()))
	}

	// A successful scan can still warn on stderr (a skipped convoy, a rig whose
	// sling contexts are unreadable). Log it, or the scan's result has no
	// visible cause.
	if warnings := strings.TrimSpace(stderr.String()); warnings != m.lastStrandedWarnings {
		m.lastStrandedWarnings = warnings
		for _, line := range strings.Split(warnings, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				m.logger("Convoy: stranded scan: %s", line)
			}
		}
	}

	var stranded []strandedConvoyInfo
	if err := json.Unmarshal(stdout.Bytes(), &stranded); err != nil {
		// Include first line of raw output for debugging (e.g., non-JSON warnings on stdout)
		raw := util.FirstLine(stdout.String())
		return nil, fmt.Errorf("parsing stranded JSON: %w (raw: %q)", err, raw)
	}

	return stranded, nil
}

// feedFirstReady iterates through all ready issues in a stranded convoy and
// dispatches the first one that can be successfully slung. Issues are skipped
// (with logging) when the prefix is unresolvable, the rig has no route, the
// rig is parked, or the sling command fails. This ensures convoys progress
// even when some issues target unavailable rigs.
func (m *ConvoyManager) feedFirstReady(c strandedConvoyInfo) {
	if len(c.ReadyIssues) == 0 {
		return
	}

	for _, issueID := range c.ReadyIssues {
		prefix := beads.ExtractPrefix(issueID)
		if prefix == "" {
			m.logger("Convoy %s: no prefix for %s, skipping", c.ID, issueID)
			continue
		}

		rig := beads.GetRigNameForPrefix(m.townRoot, prefix)
		if rig == "" {
			m.logger("Convoy %s: no rig for %s (prefix %s), skipping", c.ID, issueID, prefix)
			continue
		}

		if m.isRigParked(rig) {
			m.logger("Convoy %s: rig %s is parked, skipping %s", c.ID, rig, issueID)
			continue
		}

		m.logger("Convoy %s: feeding %s to %s", c.ID, issueID, rig)

		slingArgs := []string{"sling", issueID, rig, "--no-boot"}
		if c.BaseBranch != "" {
			slingArgs = append(slingArgs, "--base-branch="+c.BaseBranch)
		}
		cmd := exec.CommandContext(m.ctx, m.gtPath, slingArgs...)
		cmd.Dir = m.townRoot
		cmd.Env = bdMutationRoutingEnv(m.townRoot)
		util.SetProcessGroup(cmd)
		// Both streams: sling reports its rollback on stdout.
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.Stderr = &output

		if err := cmd.Run(); err != nil {
			summary, lines := util.FailureLog(err, output.String())
			m.logger("Convoy %s: sling %s failed: %s", c.ID, issueID, summary)
			for _, line := range lines {
				m.logger("Convoy %s: sling %s %s", c.ID, issueID, line)
			}
			continue
		}
		return // Successfully dispatched one issue
	}

	m.logger("Convoy %s: no dispatchable issues (all %d skipped)", c.ID, len(c.ReadyIssues))
}

// checkConvoyCompletion runs gt convoy check to auto-close a convoy whose
// tracked issues may all be closed. This handles the case where the event poll
// missed the close events (e.g., daemon restart, Dolt latency).
func (m *ConvoyManager) checkConvoyCompletion(convoyID string) {
	cmd := exec.CommandContext(m.ctx, m.gtPath, "convoy", "check", convoyID)
	cmd.Dir = m.townRoot
	cmd.Env = bdMutationRoutingEnv(m.townRoot)
	util.SetProcessGroup(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		m.logger("Convoy %s: completion check failed: %s", convoyID, util.FirstLine(stderr.String()))
	}
}

// closeEmptyConvoy runs gt convoy check to auto-close an empty convoy.
func (m *ConvoyManager) closeEmptyConvoy(convoyID string) {
	m.logger("Convoy %s: auto-closing (empty)", convoyID)

	cmd := exec.CommandContext(m.ctx, m.gtPath, "convoy", "check", convoyID)
	cmd.Dir = m.townRoot
	cmd.Env = bdMutationRoutingEnv(m.townRoot)
	util.SetProcessGroup(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		m.logger("Convoy %s: check failed: %s", convoyID, util.FirstLine(stderr.String()))
	}
}

// runStartupSweep runs one convoy check pass after a brief delay to catch
// convoys that completed while the daemon was stopped or Dolt was unavailable.
// It waits 10 seconds so Dolt has time to stabilize before the first query.
// This goroutine is not tracked in wg because it is short-lived (exits after
// a single scan) and does not need to participate in the Stop() shutdown.
func (m *ConvoyManager) runStartupSweep() {
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-m.ctx.Done():
		return
	case <-timer.C:
	}
	m.logger("Convoy: running startup sweep for stranded convoys")
	m.scan()
}
