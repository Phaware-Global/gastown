package proxy

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/steveyegge/gastown/internal/beads"
)

// A proxied bd runs on the host as the host user, so a flag that names a path
// gives a remote agent that user's file access. Each subcommand therefore lists
// the flags it accepts and everything else is refused, including flags a newer
// bd adds. The tables follow bd's flag definitions.
type bdFlagKind int

const (
	bdSwitch    bdFlagKind = iota // takes no value
	bdValue                       // takes a value
	bdStdinOnly                   // takes a path; only "-" (stdin) is accepted
	bdNoAtFile                    // takes a value; "@path" would read a file
)

var bdGlobalFlags = bdFlags(
	"--allow-stale --help -h --ignore-schema-skew --json --quiet -q --readonly --verbose -v --version -V",
	"--actor --dolt-auto-commit --format",
)

var (
	bdCreateFlags = bdFlags(
		"--dry-run --ephemeral --force --no-history --no-inherit-labels --silent --stdin --validate",
		"--acceptance --append-notes --assignee -a --body --context --defer --deps --description -d --design --due "+
			"--estimate -e --event-actor --event-category --event-payload --event-target --external-ref --id "+
			"--label --labels -l --message -m --mol-type --notes --parent --priority -p --skills --spec-id --title "+
			"--type -t --waits-for --waits-for-gate --wisp-type",
	).with(bdStdinOnly, "--body-file --description-file --design-file").with(bdNoAtFile, "--metadata")

	bdUpdateFlags = bdFlags(
		"--allow-empty-description --claim --ephemeral --history --no-history --persistent --stdin",
		"--acceptance --acceptance-criteria --add-label --append-notes --assignee -a --await-id --body --defer "+
			"--description -d --design --due --estimate -e --external-ref --message -m --notes --parent --priority -p "+
			"--remove-label --session --set-labels --set-metadata --spec-id --status -s --title --type -t "+
			"--unset-metadata",
	).with(bdStdinOnly, "--body-file --description-file --design-file").with(bdNoAtFile, "--metadata")

	bdCloseFlags = bdFlags(
		"--claim-next --continue --force -f --no-auto --suggest-next",
		"--comment --message -m --reason -r --resolution --session",
	).with(bdStdinOnly, "--reason-file")

	bdShowFlags = bdFlags(
		"--children --current --include-comments --include-dependents --local-time --long --refs --short --thread --watch -w",
		"--as-of --id",
	)

	bdListFlags = bdFlags(
		"--all --deferred --empty-description --flat --include-gates --include-infra --include-templates --long "+
			"--no-assignee --no-labels --no-pager --no-parent --no-pinned --overdue --pinned --pretty --ready "+
			"--reverse -r --skip-labels --tree --watch -w",
		"--assignee -a --closed-after --closed-before --created-after --created-before --defer-after --defer-before "+
			"--desc-contains --due-after --due-before --exclude-label --exclude-type --filter-parent --format "+
			"--has-metadata-key --id --label -l --label-any --label-pattern --label-regex --limit -n --metadata-field "+
			"--mol-type --notes-contains --offset --parent --priority -p --priority-max --priority-min --sort --spec "+
			"--state --status -s --title --title-contains --type -t --updated-after --updated-before --wisp-type",
	)

	bdReadyFlags = bdFlags(
		"--claim --explain --gated --include-deferred --include-ephemeral --plain --pretty --unassigned -u",
		"--assignee -a --exclude-label --exclude-type --has-metadata-key --label -l --label-any --limit -n "+
			"--metadata-field --mol --mol-type --offset --parent --priority -p --sort -s --type -t",
	)

	// The union of dep's subcommands.
	bdDepFlags = bdFlags(
		"--no-cycle-check --reverse --show-all-paths",
		"--blocked-by --blocks -b --depends-on --direction --format --max-depth -d --status --type -t",
	).with(bdStdinOnly, "--file")

	bdExportFlags = bdFlags("--all --include-infra --include-memories --no-memories --scrub", "")

	bdPrimeFlags = bdFlags("--export --full --hook-json --mcp --memories-only --stealth", "")

	bdStatsFlags = bdFlags("--all --assigned --no-activity", "")

	bdBlockedFlags = bdFlags("", "--parent")

	// Diagnostics only: nothing that repairs the checkout or writes a report.
	bdDoctorFlags = bdFlags(
		"--agent --check-health --deep --dry-run --orchestrator --server",
		"--check --migration --orchestrator-duplicates-threshold",
	)
)

// bdAllowedFlags is keyed by subcommand. A subcommand with no entry is refused,
// whatever the server's subcommand allowlist says.
var bdAllowedFlags = map[string]bdFlagSet{
	"blocked": bdBlockedFlags,
	"close":   bdCloseFlags,
	"create":  bdCreateFlags,
	"dep":     bdDepFlags,
	"doctor":  bdDoctorFlags,
	"export":  bdExportFlags,
	"list":    bdListFlags,
	"prime":   bdPrimeFlags,
	"ready":   bdReadyFlags,
	"show":    bdShowFlags,
	"stats":   bdStatsFlags,
	"update":  bdUpdateFlags,
}

type bdFlagSet map[string]bdFlagKind

func bdFlags(switches, values string) bdFlagSet {
	return bdFlagSet{}.with(bdSwitch, switches).with(bdValue, values)
}

func (s bdFlagSet) with(kind bdFlagKind, names string) bdFlagSet {
	for _, name := range strings.Fields(names) {
		s[name] = kind
	}
	return s
}

// checkBDArgv reports why the proxy must not run argv ("bd" first), and
// whether a permitted argv has bd read its stdin. It
// reads flags the way bd's parser does: --name=value, --name value, and short
// clusters such as -qo<path>.
func checkBDArgv(argv []string) (readsStdin bool, err error) {
	subIdx, ok := beads.BDSubcommandIndex(argv)
	if !ok {
		return false, fmt.Errorf("bd subcommand required")
	}
	sub := argv[subIdx]
	allowed, ok := bdAllowedFlags[sub]
	if !ok {
		return false, fmt.Errorf("bd %s has no list of permitted flags", sub)
	}
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		switch {
		case i == subIdx:
			continue
		case arg == "--":
			if sub == "doctor" && i+1 < len(argv) {
				return false, fmt.Errorf("bd doctor takes no path through the proxy")
			}
			return readsStdin, nil
		case len(arg) < 2 || arg[0] != '-':
			// bd doctor's positional argument is the directory to work on. A
			// value taken by a flag never reaches here.
			if sub == "doctor" {
				return false, fmt.Errorf("bd doctor takes no path through the proxy")
			}
			continue
		}

		var name, value string
		var kind bdFlagKind
		var attached bool
		lookup := func(n string) error {
			name = n
			if kind, ok = allowed[n]; ok {
				return nil
			}
			if kind, ok = bdGlobalFlags[n]; ok {
				return nil
			}
			return fmt.Errorf("bd %s flag %q is not permitted through the proxy", sub, n)
		}

		if strings.HasPrefix(arg, "--") {
			n, v, has := strings.Cut(arg, "=")
			if err := lookup(n); err != nil {
				return false, err
			}
			value, attached = v, has
		} else {
			// Switches may be bundled; the first flag that takes a value
			// owns the rest of the argument.
			for rest := arg[1:]; rest != ""; {
				if err := lookup("-" + rest[:1]); err != nil {
					return false, err
				}
				rest = rest[1:]
				if kind != bdSwitch || strings.HasPrefix(rest, "=") {
					value, attached = strings.TrimPrefix(rest, "="), rest != ""
					break
				}
			}
		}

		if kind == bdSwitch {
			if name == "--stdin" {
				set, err := strconv.ParseBool(value)
				readsStdin = readsStdin || !attached || (err == nil && set)
			}
			continue
		}
		if !attached {
			if i+1 >= len(argv) {
				return readsStdin, nil // bd rejects a flag with no value
			}
			i++
			value = argv[i]
			// Should the table be wrong about a flag taking a value, bd would
			// read this argument as a flag of its own.
			if len(value) > 1 && value[0] == '-' && !strings.HasPrefix(value, "- ") {
				return false, fmt.Errorf("bd %s: attach a value starting with \"-\" as %s=<value>", sub, name)
			}
		}
		switch {
		case kind == bdStdinOnly && value != "-":
			return false, fmt.Errorf("bd %s flag %q reads a host file; only \"-\" is permitted through the proxy", sub, name)
		case kind == bdNoAtFile && strings.HasPrefix(strings.TrimSpace(value), "@"):
			return false, fmt.Errorf("bd %s flag %q: \"@file\" values are not permitted through the proxy", sub, name)
		}
		if value == "-" && (kind == bdStdinOnly || bdReadsDashAsStdin(sub, name)) {
			readsStdin = true
		}
	}
	return readsStdin, nil
}

// bdReadsDashAsStdin reports whether bd reads stdin when this text flag's value
// is "-". Only the description flags of create and update do.
func bdReadsDashAsStdin(sub, name string) bool {
	if sub != "create" && sub != "update" {
		return false
	}
	switch name {
	case "--description", "-d", "--body", "--message", "-m":
		return true
	}
	return false
}
