# syntax=docker/dockerfile:1
#
# phei with every channel plugin in the repository; see docs/docker.md.
#
#   docker build -t phei .
#   docker buildx build --platform linux/amd64,linux/arm64 -t phei .
#
# The build stage runs on the build machine and cross-compiles. The plugins
# and phei are pure Go, except the Matrix plugin: its encryption keeps keys
# in SQLite, which needs cgo, so a cross build uses the target's gcc.

FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS build
ARG TARGETOS TARGETARCH BUILDARCH
ARG VERSION=dev
RUN <<EOF
set -eu
[ "$TARGETARCH" = "$BUILDARCH" ] && exit 0
case "$TARGETARCH" in
arm64) pkgs="gcc-aarch64-linux-gnu libc6-dev-arm64-cross" ;;
amd64) pkgs="gcc-x86-64-linux-gnu libc6-dev-amd64-cross" ;;
*) echo "no cross compiler for $TARGETARCH" >&2; exit 1 ;;
esac
apt-get update
apt-get install -y --no-install-recommends $pkgs
rm -rf /var/lib/apt/lists/*
EOF
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build <<EOF
set -eu
export GOOS="$TARGETOS" GOARCH="$TARGETARCH"
mkdir -p /out/plugins /out/data
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/dateo/phei/internal/cli.Version=$VERSION" -o /out/phei .
for dir in cmd/phei-driver-*; do
	name=$(basename "$dir")
	[ "$name" = phei-driver-matrix ] && continue
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "/out/plugins/$name" "./$dir"
done
if [ "$TARGETARCH" != "$BUILDARCH" ]; then
	case "$TARGETARCH" in
	arm64) export CC=aarch64-linux-gnu-gcc ;;
	amd64) export CC=x86_64-linux-gnu-gcc ;;
	esac
fi
CGO_ENABLED=1 go build -trimpath -tags goolm -ldflags "-s -w" -o /out/plugins/phei-driver-matrix ./cmd/phei-driver-matrix
EOF

# glibc for the Matrix plugin; nothing else: no shell, no package manager.
FROM gcr.io/distroless/base-debian13:nonroot
COPY --from=build /out/phei /usr/local/bin/phei
COPY --from=build /out/plugins/ /usr/lib/phei/plugins/
COPY --from=build --chown=nonroot:nonroot /out/data /var/lib/phei
# The licence travels with the binaries (OSPS-LE-03.02).
COPY LICENSE /usr/share/doc/phei/LICENSE
WORKDIR /var/lib/phei
VOLUME /var/lib/phei
EXPOSE 7777
ENTRYPOINT ["phei"]
CMD ["serve", "--config", "/etc/phei/phei.yaml"]
