package workerclient

import (
	"context"
	"path/filepath"
	"time"

	"github.com/steveyegge/gastown/internal/sockproto"
	"github.com/steveyegge/gastown/internal/worker"
)

// unsavedCheckTimeout bounds one check of a worktree for unsaved work.
const unsavedCheckTimeout = 20 * time.Second

// handleReleaseIdle tears a session down only if that destroys no work. A
// refused session is left as it was. It is judged only with no agent running
// and none able to start, so nothing writes between the check and the removal.
func (s *Service) handleReleaseIdle(c *connState, m *sockproto.Message) {
	refuse := func(code, msg string) {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Session: m.Session, Code: code, Msg: msg})
	}

	s.mu.Lock()
	sess := s.sessions[m.Session]
	orphaned, wasOrphan := s.orphans[m.Session]
	var worktree, busy string
	switch {
	case sess != nil:
		switch {
		case !isClosed(sess.buildDone):
			busy = "the session is still being brought up"
		case sess.replacing || (sess.exec != nil && sess.exec.state != execExited):
			busy = "the session's agent is still running"
		default:
			sess.releasing = true
			worktree = sess.worktree
		}
	case wasOrphan:
		worktree = filepath.Join(s.cfg.StateDir, "worktrees", orphaned.Rig, orphaned.Polecat)
		if err := underRoot(s.cfg.StateDir, worktree); err != nil {
			busy = err.Error()
		}
	}
	s.mu.Unlock()

	if sess == nil && !wasOrphan {
		refuse("no_session", "no such session")
		return
	}
	if busy != "" {
		refuse("busy", busy)
		return
	}

	// Bounded: this runs on the connection's read loop.
	ctx, cancel := context.WithTimeout(context.Background(), unsavedCheckTimeout)
	defer cancel()
	unsaved, err := worker.UnsavedWork(ctx, worktree)
	if err != nil {
		unsaved = "worktree state unknown: " + err.Error()
	}

	// The session may have been replaced while git ran; what was judged is
	// then not what a teardown would remove.
	s.mu.Lock()
	_, stillOrphan := s.orphans[m.Session]
	same := s.sessions[m.Session] == sess && (sess != nil && !sess.tearingDown || sess == nil && stillOrphan)
	if sess != nil && (unsaved != "" || !same) {
		sess.releasing = false
	}
	s.mu.Unlock()

	code := sockproto.CodeUnsavedWork
	if sess == nil {
		code = sockproto.CodeOrphanedUnsavedWork
	}
	switch {
	case !same:
		// First: a vanished worktree reads as unknown state, which is not
		// work being kept.
		refuse("busy", "the session changed while it was being checked")
	case unsaved != "":
		refuse(code, unsaved+" in "+worktree)
	default:
		s.handleTeardown(c, m)
	}
}
