package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/util"
)

// HostGit runs git on the machine that hosts a polecat worktree. The agent can
// write the whole worktree, .git included, so that repository's config, hooks
// and info/ files can all name programs. git therefore never opens it: HostGit
// runs against a git directory the host owns, holding copies of the worktree's
// object files. git is given no work tree either: HEAD and file contents are
// read by this process (see Snapshot).
//
// Every host-side git command against an agent-writable worktree goes through
// this type.
type HostGit struct {
	gitDir       string
	worktree     string
	head         string
	timeout      time.Duration // per local command; 0 means defaultGitTimeout
	maxFileBytes int64         // per file read; 0 means DefaultMaxFileBytes
	// onSkip, if set, is told of each path a Snapshot left unread.
	onSkip func(path string, why error)
}

const defaultGitTimeout = 2 * time.Minute

// maxRefFile bounds what is read from the agent's ref files.
const maxRefFile = 16 << 20

// hostGitSettings are git settings that would run a program or read a file the
// host did not choose. The host-owned config sets none of them; they are
// pinned so that stays true whatever that directory holds.
var hostGitSettings = []string{
	"core.hooksPath=" + os.DevNull,
	"core.fsmonitor=false",
	"core.sshCommand=false",
	"core.attributesFile=" + os.DevNull,
	"core.excludesFile=" + os.DevNull,
	"credential.helper=",
	"protocol.ext.allow=never",
}

// OpenHostGit prepares gitDir, a host-owned directory outside worktree, for
// running git on worktree. It is created if needed and keeps its refs and
// objects between calls. HEAD is read afresh on every call.
func OpenHostGit(ctx context.Context, gitDir, worktree string) (*HostGit, error) {
	if !filepath.IsAbs(gitDir) || !filepath.IsAbs(worktree) {
		return nil, fmt.Errorf("host git: git dir %q and worktree %q must be absolute", gitDir, worktree)
	}
	if within(worktree, gitDir) {
		return nil, fmt.Errorf("host git: git dir %s is inside the worktree", gitDir)
	}
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return nil, fmt.Errorf("host git: %w", err)
	}
	defer func() { _ = root.Close() }()
	head, err := readHead(root)
	if err != nil {
		return nil, fmt.Errorf("host git: worktree HEAD: %w", err)
	}

	g := &HostGit{gitDir: gitDir, worktree: worktree, head: head}
	if err := g.init(ctx); err != nil {
		return nil, err
	}
	borrowed := filepath.Join(gitDir, "borrowed")
	if err := borrowObjects(ctx, root, borrowed); err != nil {
		return nil, fmt.Errorf("host git: worktree objects: %w", err)
	}
	info := filepath.Join(gitDir, "objects", "info")
	if err := os.MkdirAll(info, 0700); err != nil {
		return nil, fmt.Errorf("host git: %w", err)
	}
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(borrowed+"\n"), 0600); err != nil {
		return nil, fmt.Errorf("host git: %w", err)
	}
	return g, nil
}

// Compact drops the objects no ref of the host repository reaches, so it holds
// no more than what its refs need however often the worktree changes.
func (g *HostGit) Compact(ctx context.Context) error {
	// repack for what git wrote as packs (large files); prune for loose.
	if _, err := g.Run(ctx, nil, "repack", "-a", "-d", "-l", "-q", "--no-write-bitmap-index"); err != nil {
		return err
	}
	_, err := g.Run(ctx, nil, "prune", "--expire=now")
	return err
}

// init creates the repository if it is not there yet. It is built aside and
// renamed into place, so an init cut short by ctx leaves no partial one.
func (g *HostGit) init(ctx context.Context) error {
	if _, err := os.Stat(g.gitDir); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(g.gitDir)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return fmt.Errorf("host git: %w", err)
	}
	tmp, err := os.MkdirTemp(parent, ".host-git-*")
	if err != nil {
		return fmt.Errorf("host git: %w", err)
	}
	defer os.RemoveAll(tmp)
	format := "sha1"
	if len(g.head) == 64 {
		format = "sha256"
	}
	// --template= keeps a system template from seeding hooks or config.
	building := &HostGit{gitDir: tmp, timeout: g.timeout}
	if _, err := building.Run(ctx, nil, "init", "--quiet", "--bare", "--template=", "--object-format="+format); err != nil {
		return err
	}
	return os.Rename(tmp, g.gitDir)
}

// Head is the commit the worktree's HEAD named when g was opened.
func (g *HostGit) Head() string { return g.head }

// Command builds a git command on the host-owned repository, which is bare:
// git is never pointed at the worktree. The environment holds nothing inherited
// beyond what git needs to start; extraEnv is appended to it.
func (g *HostGit) Command(ctx context.Context, extraEnv []string, args ...string) *exec.Cmd {
	argv := []string{"--git-dir=" + g.gitDir}
	for _, s := range hostGitSettings {
		argv = append(argv, "-c", s)
	}
	cmd := exec.CommandContext(ctx, "git", append(argv, args...)...)
	// Not the worktree: nothing relative may resolve into agent files.
	cmd.Dir = filepath.Dir(g.gitDir)
	cmd.Env = append(hostGitEnv(g.gitDir), extraEnv...)
	// A canceled command takes its transport helper with it, and one that
	// escapes the group cannot hold the output pipes open.
	// SIGTERM first, so git removes its lock files.
	util.SetGracefulProcessGroup(cmd, time.Second)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// Run runs a local git command and returns its trimmed stdout.
func (g *HostGit) Run(ctx context.Context, extraEnv []string, args ...string) (string, error) {
	var out bytes.Buffer
	if err := g.pipe(ctx, extraEnv, nil, &out, args...); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// pipe runs a local git command between stdin and stdout, under a per-command
// timeout, so a stuck one does not hold the supervisor.
func (g *HostGit) pipe(ctx context.Context, extraEnv []string, stdin io.Reader, stdout io.Writer, args ...string) error {
	timeout := g.timeout
	if timeout <= 0 {
		timeout = defaultGitTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return g.exec(ctx, extraEnv, stdin, stdout, args...)
}

// runRemote runs a command that talks to a remote, bounded only by ctx: a
// transfer on a slow link may need the caller's whole deadline, and a killed
// push keeps nothing.
func (g *HostGit) runRemote(ctx context.Context, args ...string) error {
	return g.exec(ctx, nil, nil, io.Discard, args...)
}

// exec runs Command between stdin and stdout.
func (g *HostGit) exec(ctx context.Context, extraEnv []string, stdin io.Reader, stdout io.Writer, args ...string) error {
	cmd := g.Command(ctx, extraEnv, args...)
	var errb bytes.Buffer
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = fmt.Errorf("%w (%w)", ctxErr, err)
		}
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return nil
}

func hostGitEnv(home string) []string {
	// Relative PATH entries would be looked up inside whatever directory a git
	// subprocess runs in.
	var path []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(dir) {
			path = append(path, dir)
		}
	}
	env := []string{
		"PATH=" + strings.Join(path, string(os.PathListSeparator)),
		"HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=file:http:https",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_AUTHOR_NAME=gastown-worker",
		"GIT_AUTHOR_EMAIL=worker@gastown.invalid",
		"GIT_COMMITTER_NAME=gastown-worker",
		"GIT_COMMITTER_EMAIL=worker@gastown.invalid",
	}
	for _, name := range []string{"TMPDIR", "SystemRoot"} {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// readHead resolves HEAD to an object ID by reading the ref files, so that no
// git process opens the agent's repository.
func readHead(root *os.Root) (string, error) {
	name := "HEAD"
	for range 5 {
		data, err := readRefFile(root, name)
		if errors.Is(err, fs.ErrNotExist) {
			return packedRef(root, name)
		}
		if err != nil {
			return "", err
		}
		value := strings.TrimSpace(string(data))
		target, symbolic := strings.CutPrefix(value, "ref: ")
		if !symbolic {
			if !isObjectID(value) {
				return "", fmt.Errorf("%s holds no object ID", name)
			}
			return value, nil
		}
		if !strings.HasPrefix(target, "refs/") || !filepath.IsLocal(target) {
			return "", fmt.Errorf("%s points outside refs/", name)
		}
		name = target
	}
	return "", errors.New("symbolic refs nest too deeply")
}

func packedRef(root *os.Root, name string) (string, error) {
	data, err := readRefFile(root, "packed-refs")
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", name, err)
	}
	for line := range strings.Lines(string(data)) {
		id, ref, _ := strings.Cut(strings.TrimSpace(line), " ")
		if ref == name && isObjectID(id) {
			return id, nil
		}
	}
	return "", fmt.Errorf("ref %s not found", name)
}

// readRefFile reads a file of the worktree's .git of bounded size.
func readRefFile(root *os.Root, name string) ([]byte, error) {
	f, size, err := openPlain(root, ".git/"+name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if size > maxRefFile {
		return nil, fmt.Errorf("%s is too large", name)
	}
	return io.ReadAll(io.LimitReader(f, maxRefFile))
}

func isObjectID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

// within reports whether path is dir or inside it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}
