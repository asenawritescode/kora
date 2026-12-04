# Release workflow

Moved out of `CLAUDE.md`.

## CI/CD (GitHub Actions)

On every PR and push to `main`:
- **Go**: `golangci-lint run ./...` → `go test ./...` → `go build`

On tag push (`v*`): builds binaries for linux/darwin (amd64/arm64), categorizes commits into Features/Fixes/Security/Improvements/Docs, creates a GitHub Release with download links and SHA256 checksums.

## Creating a Release

A release goes through a pull request, never a direct push to `main` (see Branch Rules). Run from a checkout of the current `main`:

```bash
make release TAG=v1.0.1 TICKET=123   # 1. opens a PR bumping VERSION and CHANGELOG.md
# ... merge the PR once Go and Lint are green ...
make release-tag TAG=v1.0.1          # 2. tags the merged commit and pushes the tag
```

`scripts/release.py` does both steps (`prepare`, `tag`; tests in `scripts/test_release.py`, run by CI):

| Step | What it does |
|------|-------------|
| `prepare` | Requires a clean checkout at the remote's `main` and an unused tag, builds, groups the commits since the previous tag by type (feat, fix, security, refactor/perf, docs) into a `CHANGELOG.md` entry, bumps `VERSION`, pushes `release/<tag>` and opens the PR |
| `tag` | Requires the bump merged, a `CHANGELOG.md` entry for the tag and the `Go` and `Lint` jobs green on the merge commit (advisory jobs do not gate), then creates the annotated tag and pushes it |

It pushes only to the `KORA_RELEASE_REMOTE` remote (default `kora-upstream`) and takes the GitHub repository from that remote's URL, so it never touches `origin`.

Pushing the tag starts the Release workflow:
- Builds `kora-linux-amd64`, `kora-darwin-amd64`, `kora-darwin-arm64` with SHA256 checksums
- Creates a GitHub Release with categorized release notes and download links
- Builds the Engine-only Docker image and pushes `smitdockerhub/kora:<version>`, `:v<version>` and `:latest`

## Version File

`VERSION` at the repo root holds the current version (e.g., `0.2.0`). `make release` bumps it in the release PR. The `go.mod` uses `go 1.25.0` (gin v1.12.0 requires it). CI uses `golangci-lint run ./...` for linting across all packages.

## Branch Rules (set in GitHub Settings → Rules → Rulesets)

- Require PR before merging to `main`
- Require status checks (`Go`) to pass
- Block force pushes
- Require linear history (rebase/squash, no merge commits)

No ruleset or branch protection is configured on GitHub today; the merge rule in Agent Rules is enforced by process.

## Docker Release (Manual — not in CI yet)

Images are built and pushed manually to Docker Hub. GitHub Actions CI (above) handles Go checks only — Docker publishing is done locally for now.

```bash
# 1. Build with version injected via ldflags
VSN=$(cat VERSION)
docker build --build-arg VERSION=$VSN -t kora:$VSN .

# 2. Test locally
docker run -d --name kora-test -p 8001:8000 \
  -e KORA_DB_TYPE=mysql \
  -e CONSOLE_EMAIL=admin@kora.local -e CONSOLE_PASSWORD=kora123 \
  kora:$VSN
curl -s http://localhost:8001/api/v1/ping
# {"message":"pong","version":"0.5.0-alpha.3"}
docker stop kora-test && docker rm kora-test

# 3. Tag for Docker Hub
docker tag kora:$VSN smitdockerhub/kora:$VSN
docker tag kora:$VSN smitdockerhub/kora:latest

# 4. Push
docker login -u smitdockerhub
docker push smitdockerhub/kora:$VSN
docker push smitdockerhub/kora:latest
```

**Image:** `smitdockerhub/kora` — supports both MySQL and LibSQL, pure Go (no CGO), ~30MB, version injected at build time.

**Dockerfile** (`/Dockerfile`): Multi-stage — Go build (CGO_ENABLED=0, ldflags for version), then Alpine runtime. The image contains the Engine only; the UI is deployed separately. `build-arg VERSION` sets the version string returned by `/api/v1/ping`.
