# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

# Cross-compile static MuPDF and Broadsheet on the build host ($BUILDPLATFORM)
# so multi-arch builds (linux/amd64 and linux/arm64) compile C at native speed
# instead of under QEMU. Both builder and distroless runtime use Debian 13
# (trixie), keeping glibc matched across architectures.

# renovate: datasource=github-releases depName=ArtifexSoftware/mupdf-downloads
ARG MUPDF_VERSION=1.28.7
ARG MUPDF_SHA256=4052527c5064dc15033f8c2d842665afd409be520c9f52945ef703e5dec9d3ea

FROM --platform=$BUILDPLATFORM golang:1.27-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS toolchain

ARG BUILDARCH
ARG TARGETARCH

# Install cross-compiler only when targeting a different arch than BUILDARCH.
RUN set -eu; \
    if [ "$TARGETARCH" != "$BUILDARCH" ]; then \
      apt-get update; \
      case "$TARGETARCH" in \
        arm64) apt-get install -y --no-install-recommends gcc-aarch64-linux-gnu binutils-aarch64-linux-gnu libc6-dev-arm64-cross ;; \
        amd64) apt-get install -y --no-install-recommends gcc-x86-64-linux-gnu binutils-x86-64-linux-gnu libc6-dev-amd64-cross ;; \
        *) echo "unsupported TARGETARCH=$TARGETARCH" >&2; exit 1 ;; \
      esac; \
      rm -rf /var/lib/apt/lists/*; \
    fi

FROM toolchain AS mupdf-builder

ARG MUPDF_VERSION
ARG MUPDF_SHA256
ARG BUILDARCH
ARG TARGETARCH

WORKDIR /tmp/mupdf
RUN set -eu; \
    url="https://github.com/ArtifexSoftware/mupdf-downloads/releases/download/${MUPDF_VERSION}/mupdf-${MUPDF_VERSION}-source.tar.gz"; \
    curl -fsSL "$url" -o mupdf.tar.gz; \
    echo "${MUPDF_SHA256}  mupdf.tar.gz" | sha256sum -c -; \
    tar -xzf mupdf.tar.gz --strip-components=1; \
    rm mupdf.tar.gz

# Build minimal static MuPDF libraries for PDF rasterization:
# - mujs=no: disable PDF JavaScript engine (smaller attack surface)
# - html=no xps=no extract=no brotli=no: omit unused document engines (also skips C++ HarfBuzz)
# - tofu_cjk=yes: omit CJK font blobs, matching go-fitz's bundled libs
# - USE_SYSTEM_LIBS=no: keep third-party codecs static inside libmupdf-third.a for distroless
RUN set -eu; \
    prefix=""; \
    if [ "$TARGETARCH" != "$BUILDARCH" ]; then \
      case "$TARGETARCH" in \
        arm64) prefix="aarch64-linux-gnu-" ;; \
        amd64) prefix="x86_64-linux-gnu-" ;; \
      esac; \
    fi; \
    make -j"$(nproc)" \
      OS=Linux \
      build=release \
      shared=no \
      USE_SYSTEM_LIBS=no \
      HAVE_X11=no \
      HAVE_GLUT=no \
      HAVE_CURL=no \
      HAVE_OBJCOPY=yes \
      mujs=no \
      html=no \
      xps=no \
      extract=no \
      brotli=no \
      tofu_cjk=yes \
      CC="${prefix}gcc" \
      AR="${prefix}ar" \
      LD="${prefix}ld" \
      RANLIB="${prefix}ranlib" \
      DESTDIR=/mupdf \
      prefix= \
      install-libs

FROM toolchain AS builder

ARG BUILDARCH
ARG TARGETARCH
ARG VERSION=dev
ARG REVISION=none
ARG BUILD_DATE=unknown

COPY --from=mupdf-builder /mupdf /mupdf

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

RUN set -eu; \
    cc="gcc"; \
    if [ "$TARGETARCH" != "$BUILDARCH" ]; then \
      case "$TARGETARCH" in \
        arm64) cc="aarch64-linux-gnu-gcc" ;; \
        amd64) cc="x86_64-linux-gnu-gcc" ;; \
      esac; \
    fi; \
    GOOS=linux GOARCH="$TARGETARCH" CGO_ENABLED=1 \
    CC="$cc" \
    CGO_CFLAGS="-I/mupdf/include" \
    CGO_LDFLAGS="-L/mupdf/lib" \
    go build -trimpath -tags "extlib static" \
      -ldflags="-s -w \
        -X github.com/kelchm/broadsheet/internal/buildinfo.Version=${VERSION} \
        -X github.com/kelchm/broadsheet/internal/buildinfo.Commit=${REVISION} \
        -X github.com/kelchm/broadsheet/internal/buildinfo.Date=${BUILD_DATE}" \
      -o /out/broadsheet-server ./cmd/broadsheet-server
RUN mkdir -p /data

FROM gcr.io/distroless/cc-debian13:nonroot@sha256:147226966a55b5d45e282d5c504872f2b0abcc2ef2a3a7eba44f8e175f872bdd
COPY --from=builder /out/broadsheet-server /usr/local/bin/broadsheet-server
COPY --from=builder --chown=nonroot:nonroot /data /data
# Soft heap ceiling: keeps render spikes GC-bounded on small hosts. Override
# (or unset with GOMEMLIMIT=off... actually set higher) for large instances.
ENV GOMEMLIMIT=256MiB \
    BROADSHEET_PORT=8080 \
    BROADSHEET_DATA_DIR=/data
VOLUME ["/data"]
EXPOSE 8080
USER nonroot
ENTRYPOINT ["/usr/local/bin/broadsheet-server"]
