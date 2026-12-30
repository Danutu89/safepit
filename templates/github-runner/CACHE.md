# A cache next to the runners: proposal

Not implemented, and open for discussion. Today `actions/cache` works through GitHub: every job downloads its cache over the internet, and Docker layers are pulled or built again. How could a job quickly have what the last one left?

## What it has to keep

1. **An owner never sees another owner's cache**, and a repository never another one's.
2. **A pull request from a fork can't change what a job on `main` will use.** GitHub's rule is the model: a run reads the caches of its own branch and of the default branch, and writes only its own; what a pull request writes is for that pull request alone.
3. The job is hostile. Nothing that it says about itself (branch, repository, event) decides anything.
4. A lost cache costs time, never a wrong result.

One fact shapes all of it: **which job a runner gets is known only once it has it.** GitHub gives a waiting job to any runner with its labels. A sandbox made because of a job on `main` may get one from a fork. So who starts the runner can't decide at the start what that job may write.

## A: disks that are kept (recommended first)

A **cache disk** is a second disk of a sandbox, mounted at `/cache`. It starts as a copy-on-write copy of a stored one, so it costs no copying and a job can only change its own copy.

- **Read:** the create names the caches to start from, the first that exists: `"cache": {"from": ["acme/app/refs/heads/main"]}`. Names belong to the owner of the API key, like snapshots.
- **Write:** nothing is kept by itself. After the job, the service that started the runner asks for it: `POST /v1/sandboxes/{id}/cache/save {"name": "acme/app/refs/heads/main"}`. It asks once GitHub has told it which job the runner had (the webhook `workflow_job` has the runner's name, the run and the branch), and the job succeeded. For a pull request it saves under the name of that pull request, or not at all. The sandbox has no say and no key for this.
- **What is on it:** the template points `/var/lib/docker`, `~/.npm`, `~/.cache` and the tool cache there. So Docker layers and package caches are there without a change to a workflow.

Repositories stay apart if the runner is registered for one repository, or in a runner group of one, so that only its jobs can get the sandbox. Without that, a job of another repository of the same organization could read the cache that the sandbox began with.

| Threat | Answer |
| --- | --- |
| A fork's pull request fills the cache with a changed package | It is written to the copy of that sandbox, which is never saved as `main` |
| A job claims to be on `main` | Nobody asks it: the service takes branch and event from GitHub's signed webhook |
| `pull_request_target` runs on the default branch with code of the fork | The service saves for `push`, `schedule` and `workflow_dispatch` only |
| A job on `main` leaves something bad | It could have changed `main`'s releases as well. Saves are kept by date, so an older one can be put back |
| Secrets in the cache | Whoever may read the repository's cache can read them, as at GitHub. `~/.docker/config.json` stays off it |
| The disk's filesystem is made to attack the kernel that mounts it | Only a guest's kernel ever mounts it, as with every disk of a sandbox |
| Two jobs save at once | The last one wins. A save is one rename, so nobody gets half of one |

**What the engine needs:** a second drive in the Firecracker runtime, a store for such disks (the block lists of [S3 snapshots](../../docs/ARCHITECTURE.md#block-lists) fit, for other nodes too), a limit and an age (7 days without use, as at GitHub) with the size counted in `max_storage_mib`, and Docker started after the disk is there: it can't be up in the template snapshot then, or has to start again.

That last point is the price: about the time that Docker needs to start, for jobs with a cache disk.

## B: answering `actions/cache` here

The programs behind `actions/cache` and BuildKit's `type=gha` ask the service at `ACTIONS_RESULTS_URL`, with a token whose `ac` claim lists which scopes the job may read and write. A server next to the sandbox could answer in its place and keep the files.

- **For it:** existing `actions/cache` steps get fast without a change. The scopes come from GitHub, signed, for the job that really runs, so rule 2 holds by GitHub's own decision.
- **Against it:** the address is set by GitHub with each job, so the egress proxy would have to read and answer TLS for `results-receiver.actions.githubusercontent.com`, which also carries logs and artifacts. The protocol is GitHub's own and changes without notice. The server must check the signature of the token and trust nothing else in the request.

## C: a mirror for registries

A read-only mirror of Docker Hub and package registries near the servers. Nobody can poison it, since it only repeats what the registry says, and it needs no notion of branches. It saves downloads, not builds.

## Recommendation

1. Measure first, on real workflows: how much of a job is downloading caches, pulling images and building layers.
2. **A**, because it is the engine's own (agents could use cache disks too), helps Docker layers most, and its rule is short: only the service saves, and only after GitHub said what ran.
3. **C** where Docker Hub's limits hurt.
4. **B** only if `actions/cache` itself is still what jobs wait for.

Open questions: whether a pull request may save for itself (more disk for a faster second push); one disk for Docker and one for the rest, so that a `docker prune` of one job doesn't cost the other; and what happens to a cache when its repository or branch is deleted.
