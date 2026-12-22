# Git

atl never edits the canonical clones' checkouts. Each rw repo of a task is a worktree at
`<task dir>/<repo>` on branch `atl/<slug>`. atl pushes only when asked.

## Base branch

`atl new --base` (TUI form: "auto" or "production patch"), after a fetch of origin unless
`--no-fetch`:

| value | branch starts from |
|---|---|
| `auto` (default) | origin's `dev`, else its `develop`, else its default branch |
| `default` or `production` | origin's default branch |
| any other name | origin's `<name>`; a name git takes for a branch, given as on origin (no `origin/` or `refs/` prefix), that must exist in every rw repo or nothing is created |

Which branches origin has, its default one and their commits are what the [pinned](#origin-pin)
origin says at the time (one more request per rw repo), not the clone's `refs/remotes/origin/*`:
those keep branches deleted on origin, and a task with the repo rw can move them. An origin that does
not say its default branch (a detached `HEAD`) gets `main`, else `master`, else an error: use
`--base <branch>`. `--no-fetch` asks nothing (it works offline) and goes by `refs/remotes/origin/*`,
the default branch being `origin/HEAD`, else `origin/main`, else `origin/master`.

This keeps a task from choosing where the next one starts, no more: the files come from the clone's
objects, which every task with the repo rw can write
([sandbox.md](sandbox.md#what-the-sandbox-does-not-do-yet)), and a reopened task goes on from a branch
`atl/<slug>` still in the clone, whoever made it (atl prints its commit).

The choice is stored on the task: repos added later resolve the same way. Each repo records
its base: `atl pr` targets it, `atl diff` compares against the commit it started from,
`atl show` prints it. A branch literally named `auto`, `default` or `production` cannot be
chosen.

### Repos with no origin

A repo with no `origin` remote is not fetched, and atl [pins](#origin-pin) it as having none
the first time it is rw in a task. Its rw worktree branches from a local branch of the clone
instead, with a warning naming the branch and commit:

| value | branch starts from |
|---|---|
| `auto`, `default` or `production` | the branch the canonical clone has checked out (a detached `HEAD` is an error) |
| any other name | the local branch `<name>` (`refs/heads/<name>`); must exist |

The same goes for `atl repo add` and for a reopen.
`atl push`, `atl fetch` and `atl pr` fail for such a repo until it gets an origin
(`git remote add origin <url>`) and you accept it on the host with `atl repo pin <repo>`.
Until then an origin in its config is refused by `atl new`, `repo add`, reopen, push, fetch and
pr alike (a task could have written it), and `atl doctor` warns of it. A repo whose origin
was pinned and later removed from its config is not one of these: atl keeps going by its pin
(`--no-fetch`, which needs the clone's `refs/remotes/origin/*`, fails).

No origin says what these branches should be: every task with the repo rw can
write the clone's git dir, and so move its branches and its `HEAD` (see
[sandbox.md](sandbox.md#what-the-sandbox-does-not-do-yet)). Check the commit the warning names
before you trust the new task's starting point.

## Worktree locks

A task container mounts the clone's `.git` but not the other tasks' worktrees, so a
`git worktree prune` or `git gc` run there would delete their registrations. atl makes each
task worktree locked (as `git worktree lock --reason "atl task <slug>"`), and locks the open
tasks' worktrees that are not (made by an older atl) when the TUI starts, on `atl new`,
`open`, `session` and `resume`, and when it starts a task's container. Its own removals
delete the lock with the worktree. `atl doctor` reports the ones not locked, and locks none.

A worktree whose registration was lost anyway (git there fails, or acts on the worktree that
took its name since) is reported then, and by `atl doctor`, with the command that repairs it:

```sh
atl repair <task>   # register its worktrees again on atl/<slug>; prints the repos repaired
```

The repair keeps the worktree's files as they are; what was staged is unstaged.

## Commits, push and fetch

Commits work in the task container. Your git config is not given to it; only `user.name` and
`user.email` (as `GIT_AUTHOR_*` / `GIT_COMMITTER_*`).

The task has no push/fetch credentials, so plain `git push`, `git fetch` and `gh` fail there.
Sessions use:

```sh
atl push [--repo R] [--force]   # push atl/<slug> of each rw repo to origin (--force-with-lease)
atl fetch [--repo R]            # git fetch origin in each repo (rw and ro)
```

In the container these ask the task's gate, which runs them on the host with your SSH agent,
`~/.ssh/config` and credentials. The request can only name the operation, one of the task's
repos and `--force`; the task is always the gate's own. So an agent can push its own branch,
never `main`, tags or another task's branch. Timeout: 10 minutes.

A push from a task runs without a terminal: an SSH key that needs a typed PIN or passphrase
fails (push from your shell instead).

## atl pr

Run on the host. Per rw repo with pushed commits: `gh pr create --repo <origin's GitHub
repo> --base <the repo's base branch>`, then the task moves to `review`; a done or cancelled
task keeps its status (atl says so). Run by the assistant, it leaves the status as it is, and
refuses a closed task. Push first.

- The PR opens in the pinned origin's repository: with a fork as `origin`, in the fork.
- An ssh alias (`git@github-work:org/api.git`) counts as github.com when `ssh -G` resolves it
  to github.com.
- `gh` runs outside the worktree, so it neither reads the repo's remotes nor runs git there.

## Origin pin

atl pins each repo's origin URLs (fetch and push, before `insteadOf` rewriting) in
`<workspace>/run/origins/<repo>.json` the first time it needs them (`atl new`/`repo add`, first
container start, first push/fetch). Push and fetch always go to the pin, through a
command-line remote; your own global `insteadOf` rules still apply. `refs/remotes/origin/*`
and `--force-with-lease` work as usual.

An rw repo with no origin is pinned as having none (`{"none": true}`; see
[Repos with no origin](#repos-with-no-origin)).

Trust on first use: if the repo's config later names another URL, atl uses the pin and
warns; a repo pinned as having none that gets an origin is refused instead (there is no
pinned URL to use). To accept the new URL, on the host:

```bash
atl repo pin <repo>
```

## How atl runs git safely

A repo's config can make git run programs (hooks, `core.fsmonitor`, filters, ssh commands),
and tasks can write that config. atl's own git on the host (status, diff, worktree add/remove,
branch cleanup, push, fetch) defends in three ways:

1. **Disabled on every call:** pager, fsmonitor, hooks, submodule recursion, auto gc, editor,
   promisor lazy fetch, and all transports except for push/fetch/remote checks, which use your
   credential helpers and ssh command, never the repo's. `atl diff` runs no external diff or
   textconv.
2. **Done without git:** the dirty check compares worktree and index itself, so no clean
   filter runs. A converted file (filter, `eol`, `working-tree-encoding`) whose stat changed
   reads as dirty.
3. **Checked and refused** when the repo's own config (`.git/config`, `config.worktree`) has:

| setting | refuses |
|---|---|
| a filter program (except the exact ones `git lfs install` writes) | `atl diff`, checkout in `atl new`/`repo add` |
| `url.*.insteadOf` / `pushInsteadOf` | push, fetch, remote check |
| `http.*`, when origin is http(s) (or a `<helper>::` URL) | push, fetch, remote check |
| with git-lfs on: `lfs.*` (except `lfs.repositoryformatversion`, `lfs.<url>.access`, `lfs.<url>.locksverify`), `remote.lfsdefault` / `lfspushdefault`, `remote.*.lfsurl` / `lfspushurl`, `http.*`, URL rewrites, or an origin other than the pin | checkout |
| with git-lfs on: `lfs.extension.*`, `lfs.customtransfer.*`, `lfs.standaloneTransferAgent` | `atl diff`, checkout |
| `include.path` / `includeIf.*.path` | all of the above |

git-lfs is on when any config, yours included, has a `filter.lfs.clean`, `smudge` or `process`
program, as `git lfs install` writes to your global config. Without it, git-lfs settings are not
refused, and `http.*` and URL rewrites only as the first rows say.

git-lfs, run by atl, never works in the clone's `.git/lfs`, which tasks can write (it would follow a
symlink there): it gets a storage directory of its own, new each time, in `<workspace>/run`. For a
checkout atl puts there the objects `.git/lfs` has (hard links; copies when `run/` and the repos are
on different file systems), and git-lfs downloads the others, which atl then adds to `.git/lfs`. A
symlink in `.git/lfs`, or `.git/lfs` itself one (a store you share between clones, say), is not
followed: those objects are downloaded for every new worktree.

A refusal names the repo, setting and value, and is logged to `<workspace>/state/refused.log`.
`atl doctor` lists, per repo, what it would refuse now. Fix: remove the setting and rerun.

The same commands, and `atl show`'s last commit, are also refused while git would read another
repository: `.git/objects/info/alternates` (a clone made with `--reference`: run
`git repack -a -d` in it, then remove the file), a symlink in `.git/objects/`, or a `commondir`
file in the clone's `.git`. `atl show` reads HEAD and its branch without following a symlink.

Push and fetch run git in a git dir of atl's own (a copy of the repo's refs, its objects, and your
system and global config, with their conditional includes taken as they apply to the repo) and
then copy the refs that changed into the repo without following a symlink: no `FETCH_HEAD` or
reflog is written in the repo. Each ref (and `.git/shallow`) is
compared and swapped under git's lock files, as git updates one: it changes only if it still has
the value it had when the push or fetch started. One that another push or fetch of the same clone
changed meanwhile is left as it is: a fetch then runs once more from the refs as they are, and
only if that one also finds a ref changed meanwhile does it fail naming it (the other refs are
updated; run `atl fetch` again); `atl push`, whose push is done, prints a warning. A pruned ref
also leaves `packed-refs`, so an older packed value does not come back.

The repo's own config is not read there, except its `remote.origin.fetch` refspecs and
`remote.origin.followRemoteHEAD=never` and, for a fetch, the filter of a partial clone; and origin
is a stand-in remote of another name. So `fetch.prune` / `fetch.pruneTags` apply only from your system or global config, and
`remote.origin.prune`, `pruneTags` and `tagOpt` from no config at all: set `fetch.prune`
globally, or run `git fetch --prune` in the repo yourself.

Worktree checks: before running git in a worktree, atl checks that it is a real directory
(not a symlink) and a worktree of that repo's canonical clone. If not, the command fails for
that repo, and closing the task stops, naming the repo and the path, even with `--force`.
Push, fetch and the PR remote check run in the canonical clone.

Limits:

- A task rewriting its config (or git dir) in a tight loop could slip a setting in between the
  check and git's read.
- With git-lfs on, a `.lfsconfig` in the commit checked out can set `lfs.url`: git-lfs then asks
  that server, not origin's, for the objects `.git/lfs` does not have, from the host (so `localhost`
  is the host's). atl does not refuse it, as repos with a separate LFS server need it.
- A partial clone (`clone --filter`) cannot be an rw repo: the checkout fails.
