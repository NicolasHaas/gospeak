# Building GoSpeak

GoSpeak uses multi-stage container builds to compile all binaries and provide a
consistent build environment for native dependencies such as PortAudio, Opus,
and OpenGL. Container base images, Windows PortAudio and Opus sources, GitHub
Actions, Go, and golangci-lint are pinned. Debian, Homebrew, and runner package
indexes remain external mutable inputs, so builds are not bit-for-bit
reproducible.

## Prerequisites

- **Podman** (or Docker) is used for container builds.
- **Go 1.27.5 or newer** is only needed for local development without
  containers.

Fresh automatic TLS identities use Go's standard-library `crypto/mldsa`
ML-DSA-44, X.509 and PKCS8 support; both peers need ML-DSA TLS signature support
as well as the required hybrid key exchange. No external crypto dependency or
algorithm setting is used. Existing/configured certificates are not converted.
The Go FIPS 140-3 module v1.0.0 does not support ML-DSA; automatic generation
fails rather than falling back (use module v1.26.0 or later).

## Quick Build

Before starting the server, prepare its data mount using the
[rootful or rootless instructions](#server-container).

### Using Docker Compose

```bash
# Build and run the server
docker compose up --build

# Or with Podman Compose
podman-compose up --build

# Extract all 4 binaries to ./bin/
docker compose --profile build run --build builder

# Windows binaries only → ./bin/
docker compose --profile build-win run --build builder-win

# Linux binaries only → ./bin/
docker compose --profile build-lin run --build builder-lin

# Run golangci-lint
docker compose --profile dev run --build lint
```

## Build Outputs

| Binary | OS | Description |
|--------|----|-------------|
| `gospeak-server` | Linux | Statically linked pure-Go server |
| `gospeak-server-win.exe` | Windows | Server binary (pure Go, CGO_ENABLED=0) |
| `gospeak-client-lin` | Linux | Client with Fyne GUI, PortAudio, Opus |
| `gospeak-client-win.exe` | Windows | Client cross-compiled with MinGW |

Release CI inspects Linux dependencies with `ldd`, Windows imports with
`objdump`, and macOS dependencies with `otool -L`. The Windows PortAudio and
Opus libraries are linked statically. Linux users need the runtime PortAudio,
Opus, OpenGL, X11, and Wayland libraries supplied by their distribution. On
Debian or Ubuntu, install
`libportaudio2 libopus0 libgl1 libx11-6 libxcursor1 libxrandr2 libxinerama1 libxi6 libxxf86vm1 libwayland-client0 libwayland-cursor0 libwayland-egl1 libxkbcommon0 libegl1`.
macOS users need `portaudio` and `opus` from Homebrew until GoSpeak ships an
application bundle.

Release tags must use SemVer without build metadata. Push one release tag at a
time and wait for its workflow to finish: GitHub Actions keeps only one pending
run in a concurrency group. Stable releases also update the `latest` container
tag; prereleases publish only their versioned tag. The GitHub release is created
only after the scanned container image has been published.

## Friday vulnerability monitoring

`Friday vulnerabilities` runs Fridays at 07:00 UTC (08:00 Zurich in winter,
09:00 in summer), or manually from Actions. GitHub may delay scheduled runs.
The workflow must be present on the default branch **main** to activate the
schedule. Every job explicitly checks out **main**, including manual runs.
Preparing a local candidate does not activate or dispatch the workflow.

Enable GitHub Settings > Notifications > Actions email/web notifications,
optionally failed workflows only. Scheduled notifications go to the workflow
creator (or the last cron editor/re-enabler); Nicolas should own that actor.
After adoption, run it manually and verify a failed run actually notifies the
intended account. Neither activation nor delivery is verified by local tests.

- Go: pinned govulncheck gates **called symbols** in the shipped Linux server
  (`CGO_ENABLED=0`, `./cmd/server/`) and native client (`CGO_ENABLED=1`,
  `-tags=nolibopusfile`, `./cmd/client/`) in the actual release build environment.
  Known vulnerable calls fail. Source-loading, scanner compatibility and network
  errors also fail; module-only mode is not a fallback. This Linux graph is not
  all-platform Go coverage and Go wrappers do not scan their C implementations.
  Separately, Trivy's conservative module inventory is **informational**,
  including upstream test/tool requirements. Only a temporary manifest is marked
  Go 1.16 to enable its go.sum merge. Every selected `go list -m all` version must
  appear in the scanner report; missing inventory or scanner errors fail.
- Linux native: builds the real `builder-lin` release client, resolves its
  `DT_NEEDED`/transitive loader closure with `readelf` and `ldd`, and maps every
  library to installed Debian package ownership and exact versions. `ldd` runs
  only on our own freshly built binary. Missing libraries, owners, versions or
  corresponding Trivy package inventory fail. Trivy scans the full builder image
  to JSON; only matched packages in that verified runtime closure gate on HIGH,
  CRITICAL and UNKNOWN advisories. Unfixed and deferred findings are retained;
  UNKNOWN requires triage. LOW/MEDIUM runtime findings remain in the report.
  Full builder findings are informational **build-supplychain exposure**, not an
  inventory of the shipped runtime. The base image and apt recipe are unchanged:
  `--pull --no-cache` does not upgrade every installed package.
- Dynamic native boundary: Mesa/GLVND drivers, ALSA plugins, Pulse/JACK backends
  and other `dlopen` libraries are **not inventoried**. Linked audio/GUI/C runtime
  dependencies and their transitive libraries remain in scope. This is not full
  runtime coverage, an installed-client inventory or every Linux distribution.
- Exceptions: initially **none**. The scan uses an empty ignore file, retains all
  statuses/unfixed findings and exposes suppressed records; the gate rejects any
  suppression. Existing ignores and deferred statuses are not accepted as
  nonapplicability. A future exception needs package/advisory identity, expiry,
  evidence and justification, with scanner-supported expiry/path semantics
  exercised before adoption. An expired or nonmatching entry must not hide a
  finding. Do not blanket-ignore zlib: Debian's MiniZip nonapplicability needs
  mapping to the actual owned library, not merely the builder's package list.
- Windows: OSV queries the exact PortAudio/Opus source commits in Containerfile,
  following pagination. All matches fail, including unscored ones. Empty results
  do **not** establish upstream indexing completeness; coverage stays UNKNOWN.
- macOS: floating Homebrew libraries and installed/bundled dylibs are **not
  covered**. Debian results and Windows commits do not establish Mac coverage.

Tool/network errors fail the relevant job, too. Read the job summary and logs
for scope, source commit, scanner/database identity, findings and errors. Full
JSON and binary/loader/ownership evidence are retained as Actions artifacts.
A green run can still contain informational advisories; it means no blocking
findings in the verified scope, not proof that no vulnerability exists.

## Container Build Stages

```mermaid
graph TB
    GO[go-base: pinned Go image] --> SRC[go-source: modules, source, version flags]
    GO --> LIN[builder-base: Linux client dependencies]
    GO --> WIN[win-deps: MinGW, static PortAudio and Opus]
    SRC --> SRV[server-builder: pure-Go native server]
    SRV --> RUNTIME[server: scratch runtime]
    RUNTIME --> SCAN[trivy-scan]
    SRC --> DEV[development: Linux dependencies and source]
    LIN --> DEV
    DEV --> CHECKS[Compose lint and test]
    DEV --> BL[builder-lin: Linux client and server]
    SRV --> BL
    SRC --> BW[builder-win: Windows client and server]
    WIN --> BW
    LIN --> TOOLS[release-base: Windows objdump plus Linux inspection libraries]
    TOOLS --> ALL[builder: all four binaries]
    BL --> ALL
    BW --> ALL
```

The `server` target never installs system packages or builds clients. The
`builder-lin` and `builder-win` targets compile only their platform's binaries;
only `builder` joins both paths. Compose lint/test use `development` without
compiling release binaries first. Linux outputs use the container platform's
architecture; Windows outputs remain `amd64`.

### Layer Caching Strategy

1. **System dependencies** are installed before source copies and release
   metadata.
2. **Windows native libraries** depend on their pinned source refs and CMake
   config, not Go source or version metadata.
3. **Go modules** stay cached until `go.mod` or `go.sum` changes.
4. **Go source and version flags** feed only the requested build paths. Source
   changes rerun compilation, not apt or CMake.

## Server Container

The server runs as UID:GID `10001:10001`; `/data` is owned by that account with
mode `0700`. Fresh named volumes inherit this directory. The supplied Compose
files drop all Linux capabilities and set `no-new-privileges`.

For a fresh development Compose bind mount with a rootful engine without
user-namespace remapping, run `sudo install -d -m 0700 -o 10001 -g 10001 ./data`
before starting. For rootless Podman, run
`podman unshare install -d -m 0700 -o 10001 -g 10001 ./data` as the invoking
user on a fresh path instead; do not first assign host UID 10001. Other engines,
including rootless Docker, require their own user-namespace/mapping procedure:
container UID 10001 is not necessarily host UID 10001.

For existing bind mounts or named volumes, stop the server and restart/update
automation, take a private backup, and migrate only the dedicated GoSpeak data
path without following symlinks. The directory and its database, sidecars,
certificates and bootstrap file must belong to container UID:GID `10001:10001`;
retain `0700` directories and `0600` private files. Rootless namespace ownership
changes work only on accessible data owned by or mapped to that rootless user.
Data owned by host root or an external host UID (including host UID 10001)
requires a privileged, explicitly scoped migration to the engine's actual mapped
host owner first; an unprivileged namespace chown cannot repair it. Verify
ownership and modes in the engine's namespace before starting or enabling
auto-updates; wrong ownership fails closed. The image does not repair
permissions or start as root.

The runtime image contains only the statically linked server. It has no shell,
package manager, C runtime, or CA bundle because the server accepts inbound TLS
connections but does not make outbound TLS requests.

```bash
# Run standalone server
docker run -p 9600:9600 -p 9601:9601/udp \
  -v gospeak-data:/data \
  gospeak-server

# The server stores its database and TLS certs in /data
```

### Server Flags

The [server options reference](../deploy/README.md#server-options) lists all
flags, defaults, and supported limits.

File-backed exports require an existing `-db` source. A missing source fails
before database creation or migration. Normal server startup still creates a
missing database.

## Local Development (Without Containers)

For local development, you need the native dependencies installed:

### Linux (Debian/Ubuntu)

```bash
sudo apt install build-essential pkg-config \
  portaudio19-dev libopus-dev libgl1-mesa-dev \
  libx11-dev libxcursor-dev libxrandr-dev libxinerama-dev \
  libxi-dev libxxf86vm-dev \
  libwayland-dev libxkbcommon-dev libegl-dev

go build -tags nolibopusfile ./cmd/server/
go build -tags nolibopusfile ./cmd/client/
```

### Windows

Use the container build to cross-compile, or open an MSYS2 MinGW 64-bit shell,
put Go on `PATH`, and install PortAudio and Opus:

```bash
pacman -S --needed mingw-w64-x86_64-toolchain mingw-w64-x86_64-pkgconf \
  mingw-w64-x86_64-portaudio mingw-w64-x86_64-opus

export CGO_ENABLED=1
export CC=gcc
export PKG_CONFIG_PATH=/mingw64/lib/pkgconfig
go build -tags nolibopusfile ./cmd/server/
go build -tags nolibopusfile ./cmd/client/
```

### macOS

Go 1.27 builds require macOS 13 Ventura or newer. Install the Xcode Command Line
Tools first so a C compiler is available, then:

```bash
brew install pkg-config portaudio opus
go build -tags nolibopusfile ./cmd/server/
go build -tags nolibopusfile ./cmd/client/
```
