package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/anatolykoptev/vaelor/internal/credscrub"
	"github.com/anatolykoptev/vaelor/internal/slugparse"
	"github.com/anatolykoptev/vaelor/internal/strutil"
	"golang.org/x/sync/singleflight"
)

// dirPerm is the permission mode for created workspace directories.
const dirPerm = 0o750

// CloneOpts controls how a repository is cloned.
type CloneOpts struct {
	// Slug is the owner/repo slug used for directory naming.
	Slug string

	// Ref is the branch, tag, or commit SHA to check out.
	// Empty means the default branch.
	Ref string

	// DestDir is the parent directory where the clone will be placed.
	// A subdirectory named after the repo slug will be created inside; a
	// non-default Ref gets its own (see strutil.CloneRefDir).
	DestDir string

	// GithubToken authenticates clones and refreshes (private repos, higher
	// rate limits). It is handed to git through a host-scoped credential
	// helper (see gitAuthEnv) and is never placed in a URL.
	GithubToken string

	// AuthHost is the host ("host[:port]") the token was issued by. The token
	// is only ever sent to a clone URL on exactly this host. Empty means
	// github.com.
	AuthHost string

	// AuthUser is the HTTP Basic username paired with the token.
	// Empty means "x-access-token" (GitHub); GitLab uses "oauth2".
	AuthUser string

	// CloneURL is a pre-built HTTPS clone URL. When non-empty, it is used
	// directly and the default github.com URL is skipped. It must not carry
	// credentials. Slug is still required for directory naming.
	CloneURL string

	// TokenFunc returns a fresh token for authenticated git operations.
	// When set, it is called before each refreshClone to obtain a current
	// installation token (ghs_, ~1h TTL). Overrides GithubToken for refreshes.
	// When nil, refreshClone falls back to GithubToken (if any).
	TokenFunc func(ctx context.Context) (string, error)
}

// ErrInvalidRef is returned for a ref that git would read as an option.
var ErrInvalidRef = errors.New("invalid ref: must not start with \"-\"")

// CloneResult contains the result of a successful clone.
type CloneResult struct {
	// LocalPath is the absolute path to the cloned repository root.
	LocalPath string

	// Ref is the actual ref checked out (may differ if HEAD was resolved)..
	Ref string
}

// IsRemote returns true if the input looks like a GitHub slug or URL rather
// than a local filesystem path.
func IsRemote(input string) bool {
	if IsWordPressPlugin(input) {
		return false
	}
	if strings.HasPrefix(input, "/") || strings.HasPrefix(input, "./") || strings.HasPrefix(input, "../") {
		return false
	}
	_, err := NormalizeSlug(input)
	return err == nil
}

// NormalizeSlug extracts the canonical "owner/repo" form from any of:
//   - owner/repo
//   - github.com/owner/repo[.git]
//   - gitlab.com/owner/repo[.git]
//   - https?://github.com/owner/repo[.git]
//   - https?://gitlab.com/owner/repo[.git]
//   - git@github.com:owner/repo[.git]
//   - git@gitlab.com:owner/repo[.git]
//
// Returns an error if the input does not match any recognised form.
// This is a thin wrapper around slugparse.Parse.
func NormalizeSlug(input string) (string, error) {
	return slugparse.Parse(input)
}

// CloneRepo performs a shallow git clone of the given repository into DestDir.
// If Ref is specified, it checks out that ref after cloning. Each ref has its
// own directory, so a caller asking for one ref never reads, or resets, the
// tree of another.
//
// When a cached clone already exists, it is refreshed in-place via
// git fetch + reset. If the in-place refresh fails (corrupt repo, network blip,
// missing ref), a fresh clone is performed into a temporary sibling directory
// which is then atomically swapped into place (see atomicDirectorySwap).
//
// A COLD clone is likewise built in a temporary sibling directory
// (see tmpCloneSibling) and published onto localPath with a single
// os.Rename once the clone completed, so localPath only ever exists as a
// COMPLETE tree. The cache-hit os.Stat below is therefore a truthful signal:
// a caller staggering into a running cold-clone flight misses the stat, joins
// the in-flight flight (same key) and receives the finished tree — it never
// observes a half-written repo or swaps one away under a running checkout
// (#832).
//
// The atomic swap guarantees that concurrent readers (e.g. WalkDir +
// indexParseParallel) always see either the old snapshot or the new one —
// never a half-deleted intermediate state that causes ENOENT during file reads.
//
// Disk note: during the swap the workspace directory briefly holds both
// the old clone and the new tmp clone. If the volume is critically full
// (< 2× repo size free) the clone step may fail; the tmp directory is
// cleaned up before the error is returned.
func CloneRepo(ctx context.Context, opts CloneOpts) (*CloneResult, error) {
	// A caller whose ctx is already done gets ctx.Err() BEFORE the
	// single-flight fn launches: the cold clone runs on a decoupled ctx
	// (cloneOpTimeout), so a clone started here would keep writing into
	// DestDir for up to 10m after this call returned — racing any
	// caller-owned cleanup of DestDir (#798/#734).
	// Cancellation landing in the window between this check and the fn's
	// first statement still launches the clone — accepted: the flight
	// belongs to all same-key waiters, not to the dead caller (a per-caller
	// check inside the fn would reintroduce leader-ctx poisoning), and in
	// production DestDir is the shared workspace where a completed clone
	// stays useful to the next caller.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Every git call below takes the ref from here, so this is the one check.
	if strings.HasPrefix(opts.Ref, "-") {
		return nil, fmt.Errorf("%w: %q", ErrInvalidRef, opts.Ref)
	}
	// "HEAD" names the default branch: share its directory.
	if opts.Ref == "HEAD" {
		opts.Ref = ""
	}
	slug, err := NormalizeSlug(opts.Slug)
	if err != nil {
		return nil, err
	}

	repoName := filepath.Base(slug)
	localPath := strutil.CloneRefDir(filepath.Join(opts.DestDir, strings.ReplaceAll(slug, "/", "_")), opts.Ref)

	// Cache hit — refresh to remote HEAD instead of trusting on-disk state.
	if _, statErr := os.Stat(localPath); statErr == nil {
		if err := refreshClone(ctx, localPath, opts.Ref, buildCloneURL(opts, slug), opts.AuthUser, opts.authHost(), refreshTokenFunc(opts)); err == nil {
			return &CloneResult{LocalPath: localPath, Ref: opts.Ref}, nil
		}
		// Refresh failed (corrupt repo, network blip, missing ref) — perform
		// an atomic re-clone so localPath is never absent for concurrent readers.
		if err := atomicReclone(ctx, opts, localPath, repoName); err != nil {
			return nil, err
		}
		return &CloneResult{LocalPath: localPath, Ref: opts.Ref}, nil
	}

	cloneURL := buildCloneURL(opts, slug)
	auth := gitAuthEnv(cloneURL, opts.AuthUser, opts.GithubToken, opts.authHost())
	// Single-flight per localPath on the cold-clone path: the first caller
	// clones; concurrent callers for the SAME (slug, ref) localPath
	// await its result instead of each launching their own git clone into the
	// same directory. Pre-fix, two code_search calls on a never-cloned
	// owner/repo both entered runClone and raced into the same localPath
	// (partial trees, double fetch, one call's ReleaseCloneRef→CleanupCloneDir
	// wiping a dir another was mid-write on — #676/#677). Distinct localPaths
	// are distinct single-flight keys, so unrelated repos still clone in
	// parallel — no false serialization.
	//
	// Modeled on golang.org/x/sync/singleflight.Group.DoChan + the in-house
	// internal/goanalysis/cached_loader.go usage (which itself models on
	// canonical singleflight, the same primitive Sourcegraph's gitserver
	// lock.go prevents concurrent same-repo clones with). The shared clone
	// runs under a DECOUPLED context (context.Background()+cloneOpTimeout, not
	// any caller's ctx) so a caller giving up early returns its own ctx.Err()
	// without killing the in-flight clone for the other waiters — the
	// leader-ctx-poisoning failure goanalysis PR #294 fixed.
	//
	// Cleanup interaction with cloneRefs: runCloneFn completes the full tree
	// BEFORE any waiter receives the CloneResult (singleflight shares the
	// result only after the fn returns). Each waiter then acquires its own
	// cloneRefs refcount in workspace.RemoteSource.Root (after CloneRepo
	// returns), so the dir is removed only at refcount=0 — a waiter never
	// observes a half-written or wiped tree.
	ch := cloneGroup.DoChan(localPath, func() (any, error) {
		cloneCtx, cancel := context.WithTimeout(context.Background(), cloneOpTimeout)
		defer cancel()
		if err := os.MkdirAll(opts.DestDir, dirPerm); err != nil {
			return nil, fmt.Errorf("create dest dir: %w", err)
		}
		// Publish-by-rename (#832): the clone is built in a tmp sibling and
		// moved onto localPath with os.Rename only after runCloneFn returned
		// nil, so localPath only ever exists as a COMPLETE tree. Pre-fix the
		// flight cloned straight into localPath, which existed while git was
		// still checking files out: a STAGGERED caller (arriving after the
		// directory was created but before the checkout finished) took the
		// cache-hit branch, refreshClone failed on the half-written repo and
		// atomicReclone swapped a new clone under the still-running checkout
		// (exit 128, "unable to create file ... No such file or directory").
		tmpDest := tmpCloneSibling(localPath)
		if err := runCloneFn(cloneCtx, cloneURL, opts.Ref, tmpDest, auth); err != nil {
			_ = os.RemoveAll(tmpDest)
			return nil, fmt.Errorf("git clone %s: %w", repoName, err)
		}
		// serveExisting drops the tmp sibling and serves the tree another
		// process published at localPath — the single shared exit for both
		// cross-process publish races below so they cannot drift.
		serveExisting := func() (any, error) {
			_ = os.RemoveAll(tmpDest)
			return &CloneResult{LocalPath: localPath, Ref: opts.Ref}, nil
		}
		// localPath appeared while this flight was cloning (another process
		// published its own clone): do not overwrite it — drop the sibling
		// and serve the existing tree.
		if _, err := os.Stat(localPath); err == nil {
			return serveExisting()
		}
		if err := publishRenameFn(tmpDest, localPath); err != nil {
			// The Stat above and this rename are not atomic: another process
			// may have published localPath in between, failing the rename
			// (ENOTEMPTY) although a complete clone now exists. Re-stat once
			// and serve the existing tree instead of erroring out (#1130 N1).
			if _, statErr := os.Stat(localPath); statErr == nil {
				return serveExisting()
			}
			_ = os.RemoveAll(tmpDest)
			return nil, fmt.Errorf("git clone %s: %w", repoName, err)
		}
		return &CloneResult{LocalPath: localPath, Ref: opts.Ref}, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*CloneResult), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// atomicReclone clones into a sibling tmp directory, then atomically swaps it
// into finalDest using atomicDirectorySwap (renameat2 RENAME_EXCHANGE on Linux,
// two-step rename on other platforms).
//
// On Linux: the RENAME_EXCHANGE syscall is a single atomic kernel operation —
// finalDest is never absent at any point during the swap.
//
// On other platforms: a two-step rename is used with a sub-microsecond window
// where finalDest may be absent (see clone_swap_other.go).
func atomicReclone(ctx context.Context, opts CloneOpts, finalDest, repoName string) error {
	slug, _ := NormalizeSlug(opts.Slug) // already validated by caller
	tmpDest := tmpCloneSibling(finalDest)

	cloneURL := buildCloneURL(opts, slug)
	auth := gitAuthEnv(cloneURL, opts.AuthUser, opts.GithubToken, opts.authHost())
	if err := runClone(ctx, cloneURL, opts.Ref, tmpDest, auth); err != nil {
		// Clone failed — clean up the (possibly partial) tmp directory.
		_ = os.RemoveAll(tmpDest)
		return fmt.Errorf("git clone %s (atomic re-clone): %w", repoName, err)
	}

	if err := atomicDirectorySwap(tmpDest, finalDest); err != nil {
		return fmt.Errorf("atomic re-clone swap: %w", err)
	}
	return nil
}

// tmpCloneSibling returns the temporary sibling directory a clone is built in
// before being published into finalDest: <finalDest>.tmp.<ns>, where <ns> is
// the current nanosecond timestamp in base36 — two clones of the same
// destination never collide. ONE source of truth for the tmp-clone naming:
// both atomicReclone (swap-into-place) and CloneRepo's cold-clone flight
// (publish-by-rename, #832) stage through it.
func tmpCloneSibling(finalDest string) string {
	return finalDest + ".tmp." + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// authHost returns the token issuer host, defaulting to github.com.
func (o CloneOpts) authHost() string {
	if o.AuthHost != "" {
		return o.AuthHost
	}
	return defaultAuthHost
}

// buildCloneURL constructs the credential-free git clone URL from CloneOpts.
// Userinfo on a caller-supplied CloneURL is stripped, not trusted away.
func buildCloneURL(opts CloneOpts, slug string) string {
	if opts.CloneURL != "" {
		if u, err := url.Parse(opts.CloneURL); err == nil && u.User != nil {
			u.User = nil
			return u.String()
		}
		return opts.CloneURL
	}
	return fmt.Sprintf("https://github.com/%s.git", slug)
}

// cloneOpTimeout bounds a single cold git clone performed under the per-
// localPath single-flight. It is applied to a DECOUPLED context
// (context.Background(), not any caller's ctx) so a caller giving up early
// cannot cancel the in-flight clone out from under other waiters — see
// CloneRepo. Matches internal/goanalysis's defaultTimeout (10m), the
// in-house convention for a shared, caller-decoupled expensive op.
const cloneOpTimeout = 10 * time.Minute

// cloneGroup coalesces concurrent cold-clone calls for the same localPath
// into a single in-flight git clone — see CloneRepo.
var cloneGroup singleflight.Group

// runCloneFn is the indirection through which the cold-clone path calls the
// real git clone. It exists purely for testability: white-box tests in this
// package swap it for a counting/barrier-controlled fake to deterministically
// exercise the per-localPath single-flight without shelling out to git — the
// same seam shape as internal/goanalysis/cached_loader.go's loadPackagesFn.
var runCloneFn = runClone

// publishRenameFn is the indirection through which the cold-clone flight
// publishes the finished tmp sibling onto localPath. Same test-only seam
// shape as runCloneFn: white-box tests swap it to deterministically exercise
// the cross-process publish race (#1130 N1). Production uses os.Rename.
var publishRenameFn = os.Rename

// refreshTokenFunc returns the token source for a cache-hit refresh: the
// caller's TokenFunc, else a static func over GithubToken, else nil.
func refreshTokenFunc(opts CloneOpts) func(ctx context.Context) (string, error) {
	if opts.TokenFunc != nil {
		return opts.TokenFunc
	}
	if opts.GithubToken != "" {
		tok := opts.GithubToken
		return func(context.Context) (string, error) { return tok, nil }
	}
	return nil
}

// bloblessFilter is the partial-clone filter used by every fetch/clone in
// this file: objects are fetched without blobs until checked out.
const bloblessFilter = "--filter=blob:none"

// runClone executes the git clone command into dest. authEnv is the
// credential environment from gitAuthEnv (nil for anonymous clones).
//
// `git clone --branch` accepts only a branch or tag name, so when ref is a
// commit SHA the clone fails with "Remote branch <sha> not found". In that
// case (and only then — the --branch attempt always goes first, so a branch
// named like hex keeps working) a commit-SHA ref falls back to the pinned-
// commit path (see cloneCommitRef).
//
// dest is a fresh path the caller owns: the fallback deletes whatever is
// there before building (see cloneCommitRef). The two current callers —
// CloneRepo's cold path and atomicReclone — both pass a fresh path.
func runClone(ctx context.Context, cloneURL, ref, dest string, authEnv []string) error {
	args := []string{"clone", "--depth=2", "--single-branch", bloblessFilter}
	if ref != "" {
		args = append(args, "--branch", ref)
	}
	args = append(args, cloneURL, dest)

	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = gitChildEnv(os.Environ(), authEnv)

	out, err := cmd.CombinedOutput()
	if err != nil {
		if isHexCommitRef(ref) {
			if ferr := cloneCommitRef(ctx, cloneURL, ref, dest, authEnv); ferr != nil {
				return fmt.Errorf("%w\ncommit-id fallback: %w", gitOutputError("", err, out), ferr)
			}
			return nil
		}
		return gitOutputError("", err, out)
	}
	return nil
}

// Minimum and maximum lengths of an accepted (possibly abbreviated) hex
// commit id, and the full lengths of SHA-1 / SHA-256 object ids.
const (
	minCommitIDLen = 7
	maxCommitIDLen = 64
	sha1IDLen      = 40
	sha256IDLen    = 64
)

// isHexCommitRef reports whether ref looks like a full or abbreviated hex
// commit id: 7 to 64 lowercase hex characters.
func isHexCommitRef(ref string) bool {
	if len(ref) < minCommitIDLen || len(ref) > maxCommitIDLen {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// cloneCommitRef checks out a pinned commit id into dest via git init +
// fetch + detached checkout — the path used when `git clone --branch` fails
// on a commit-SHA ref. A full-length id is fetched directly with a depth-1
// blobless fetch of that id; an abbreviated id cannot be fetched by name
// (git refuses "couldn't find remote ref"), so the remote heads are fetched
// blobless with no depth limit and the abbreviation is resolved locally.
// A failed fallback removes dest so the caller's retry never meets a
// half-built directory. An id the origin does not have returns an error —
// it never falls back to the default branch.
//
// dest is a fresh path the caller owns: anything already there is deleted
// (the os.RemoveAll below). The two current callers — CloneRepo's cold path
// and atomicReclone — both pass a fresh path.
func cloneCommitRef(ctx context.Context, cloneURL, ref, dest string, authEnv []string) error {
	if err := os.RemoveAll(dest); err != nil {
		return fmt.Errorf("clone commit %s: remove partial clone dir: %w", ref, err)
	}
	if err := os.MkdirAll(dest, dirPerm); err != nil {
		return fmt.Errorf("clone commit %s: create clone dir: %w", ref, err)
	}
	if err := runCommitRefSteps(ctx, cloneURL, ref, dest, authEnv); err != nil {
		_ = os.RemoveAll(dest)
		return err
	}
	return nil
}

// runCommitRefSteps runs the git init / fetch / checkout sequence for
// cloneCommitRef inside dest. dest must exist and be empty.
func runCommitRefSteps(ctx context.Context, cloneURL, ref, dest string, authEnv []string) error {
	runGit := func(args ...string) error {
		// #nosec G204 -- git subcommand args come from runClone/cloneCommitRef
		// internal callers; no shell involved. Only ref is validated upstream
		// (isHexCommitRef in runClone); cloneURL comes from the caller and is
		// passed to git as a plain argument, never through a shell.
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dest
		cmd.Env = gitChildEnv(os.Environ(), authEnv)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return gitOutputError("", err, out)
		}
		return nil
	}
	full := len(ref) == sha1IDLen || len(ref) == sha256IDLen

	if err := runGit("init", "-q"); err != nil {
		return err
	}
	if err := runGit("remote", "add", "origin", cloneURL); err != nil {
		return err
	}
	fetch := []string{"fetch", bloblessFilter, "origin"}
	if full {
		fetch = []string{"fetch", "--depth=1", bloblessFilter, "origin", ref}
	}
	if err := runGit(fetch...); err != nil {
		return err
	}
	checkout := ref
	if full {
		checkout = "FETCH_HEAD"
	}
	return runGit("checkout", "--detach", "--quiet", checkout)
}

// refreshClone updates an existing shallow clone at localPath to match
// remote origin's tip of ref (or default HEAD when ref is empty).
// When tokenFunc is non-nil it is called to obtain a fresh token; the token is
// injected via GIT_CONFIG_COUNT env variables (see gitAuthEnv) so .git/config
// is never modified. The credential is only sent when remoteURL's host is
// issuerHost; user is the Basic username ("" = x-access-token).
// Returns an error if any git operation fails so the caller can wipe
// and re-clone instead of trusting potentially stale state.
func refreshClone(ctx context.Context, localPath, ref, remoteURL, user, issuerHost string, tokenFunc func(ctx context.Context) (string, error)) error {
	branch := ref
	if branch == "" {
		branch = "HEAD"
	}
	fetch := exec.CommandContext(ctx, "git", "-C", localPath,
		"fetch", "--depth=2", "origin", branch)
	var authEnv []string
	if tokenFunc != nil {
		tok, err := tokenFunc(ctx)
		if err != nil {
			return fmt.Errorf("refresh token: %w", err)
		}
		authEnv = gitAuthEnv(remoteURL, user, tok, issuerHost)
	}
	fetch.Env = gitChildEnv(os.Environ(), authEnv)
	if out, err := fetch.CombinedOutput(); err != nil {
		return gitOutputError("git fetch", err, out)
	}
	reset := exec.CommandContext(ctx, "git", "-C", localPath,
		"reset", "--hard", "FETCH_HEAD")
	if out, err := reset.CombinedOutput(); err != nil {
		return gitOutputError("git reset", err, out)
	}
	return nil
}

// gitOutputError builds the error for a failed git child process: err (with
// the "prefix: " lead-in when prefix is non-empty) followed by the sanitised
// git output on a new line. When the child printed nothing the error is the
// bare err text — no trailing blank line.
// Mutation: put "%w\n%s" back (trailing blank line when output is empty).
func gitOutputError(prefix string, err error, out []byte) error {
	s := sanitizeGitOutput(string(out))
	if s == "" {
		if prefix != "" {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		return err
	}
	if prefix != "" {
		return fmt.Errorf("%s: %w\n%s", prefix, err, s)
	}
	return fmt.Errorf("%w\n%s", err, s)
}

// sanitizeGitOutput removes credential material from git output before it is
// wrapped into an error: lines carrying an Authorization header or
// extraheader, then any URL userinfo or token-shaped string.
func sanitizeGitOutput(s string) string {
	lines := strings.Split(s, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(line, "Authorization:") || strings.Contains(line, "extraheader") {
			continue
		}
		filtered = append(filtered, line)
	}
	return credscrub.Scrub(strings.Join(filtered, "\n"))
}

// CleanupCloneDir removes a cloned repository directory from disk.
func CleanupCloneDir(localPath string) error {
	return os.RemoveAll(localPath)
}
