# Release Process

## Overview

All services (**apigw**, **sealer_lunahsm**, **sealer_softhsm**, **validator**, **queue**) are released together under a single shared version tag. Targets come from `.central/common.mk` (synced with `central-sync.sh`).

### Tag format

```text
v<major>.<minor>.<patch>
```

---

## Quick Start

```bash
# Bump patch (default), build and push images as vX.Y.Z and :dev
make docker-release

# Bump minor or major
make docker-release BUMP=minor
make docker-release BUMP=major

# Tag only, no images
make release

# Promote to production (:latest), no rebuild
make release-prod              # newest vX.Y.Z
make release-prod TAG=v1.2.3   # a specific version

# Publish an existing tag
make docker-build docker-push VERSION=vX.Y.Z
```

## What `docker-release` Does

1. Runs on `main` with a clean tree (override with `FORCE=true`).
2. Finds the latest `vX.Y.Z` tag and bumps it according to `BUMP`.
3. Writes a section to `CHANGELOG.md` and commits it.
4. Builds all images as `vX.Y.Z`.
5. Creates the annotated tag and pushes it with the branch.
6. Pushes the images, then tags and pushes them as `:dev`. If a push fails, the commands to finish by hand are printed.

## Pre-requisites

- You must have push access to the repository.
- You must be logged in to `docker.sunet.se` (`docker login docker.sunet.se`).

## Docker Images

| Image             | Dockerfile                          |
| ----------------- | ----------------------------------- |
| `apigw`           | `docker/apigw/Dockerfile`           |
| `sealer_lunahsm`  | `docker/sealer/lunahsm/Dockerfile`  |
| `sealer_softhsm`  | `docker/sealer/softhsm/Dockerfile`  |
| `validator`       | `docker/validator/Dockerfile`       |
| `queue`           | `docker/queue/Dockerfile`           |

Each is pushed to `docker.sunet.se/eduseal/<image>` as `:vX.Y.Z` and `:dev`; `make release-prod` adds `:latest`.

## Troubleshooting

| Error                                 | Cause                  | Fix                                      |
| ------------------------------------- | ---------------------- | ---------------------------------------- |
| `BUMP must be major, minor, or patch` | Invalid bump type      | Use `BUMP=major`, `minor`, `patch`       |
| `tag already exists`                  | Version already exists | Bump again or check tags                 |
| `not on main`                         | Wrong branch           | Switch to `main` or use `FORCE=true`     |
| `working tree is dirty`               | Uncommitted changes    | Commit first or use `FORCE=true`         |
