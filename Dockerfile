ARG CODENAME
ARG MOUNTPOINT_S3_DRIVER_VERSION=v2.9.2
# 多架构 manifest digest：钉版必须同时钉 tag 与 digest，防止上游重打 tag。
ARG MOUNTPOINT_S3_DRIVER_DIGEST=sha256:273fdf259b12e51458bcb8f58c7bd288cd36f4ec8cc1415817af343ff2f5867d

# csi-driver 构建 stage（复用 drycc 统一的 go-dev 工具链）
# go 由 install-stack 装在 /opt/drycc/go；build 阶段不经 init-stack entrypoint，需显式 PATH。
FROM registry.drycc.cc/drycc/go-dev AS csi-builder
ENV PATH="/opt/drycc/go/bin:${PATH}"
ARG CSI_VERSION=dev
WORKDIR /src/csi
COPY csi/go.mod csi/go.sum ./
RUN go mod download
COPY csi ./
RUN CGO_ENABLED=0 go build \
      -ldflags "-s -w -X github.com/drycc/storage/csi/driver.Version=${CSI_VERSION}" \
      -o /csi-driver ./cmd/driver

# Mountpoint for S3 二进制来源（仅借二进制；多架构 manifest 由 buildx 按平台解析）
FROM public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:${MOUNTPOINT_S3_DRIVER_VERSION}@${MOUNTPOINT_S3_DRIVER_DIGEST} AS mountpoint

FROM registry.drycc.cc/drycc/base:${CODENAME}

ARG DRYCC_UID=1001 \
  DRYCC_GID=1001 \
  DRYCC_HOME_DIR=/data \
  RUSTFS_VERSION="1.0.0" \
  OPENTELEMETRY_COLLECTOR_VERSION=0.164.0 \
  TARGETARCH \
  GEESEFS_VERSION="v0.43.9" \
  GEESEFS_SHA256_AMD64="8253f0bad8070f504b3ca94a76919d9617252e7ffae04efca9ca54d5cfbaaca8" \
  GEESEFS_SHA256_ARM64="d2a47ea0833c2369e1f7ba92cada1c8caadd0e91144f4219fd0ce6a483e52461"

COPY rootfs/etc/otelcol /etc/otelcol
COPY --from=csi-builder /csi-driver /usr/bin/csi-driver
COPY --from=mountpoint /mountpoint-s3/bin/mount-s3 /usr/bin/mountpoint

RUN groupadd drycc --gid ${DRYCC_GID} \
  && useradd drycc -u ${DRYCC_UID} -g ${DRYCC_GID} -s /bin/bash -m -d ${DRYCC_HOME_DIR} \
  && install-packages dnsutils fuse3 libfuse2 curl \
  && install-stack rustfs $RUSTFS_VERSION \
  && install-stack opentelemetry-collector $OPENTELEMETRY_COLLECTOR_VERSION \
  && ARCH="${TARGETARCH:-$(uname -m)}" \
  && case "$ARCH" in \
       x86_64|amd64) ARCH=amd64; GEESUM="$GEESEFS_SHA256_AMD64" ;; \
       aarch64|arm64) ARCH=arm64; GEESUM="$GEESEFS_SHA256_ARM64" ;; \
       *) echo "unsupported arch: $ARCH" >&2; exit 1 ;; \
     esac \
  && curl -fsSL --retry 3 -o /tmp/geesefs \
       "https://github.com/yandex-cloud/geesefs/releases/download/${GEESEFS_VERSION}/geesefs-linux-${ARCH}" \
  && echo "${GEESUM}  /tmp/geesefs" | sha256sum -c - \
  && install -m 0755 /tmp/geesefs /usr/bin/geesefs \
  && rm -f /tmp/geesefs \
  && install -d /usr/share/licenses/mountpoint /usr/share/licenses/geesefs \
  && curl -fsSL --retry 3 -o /usr/share/licenses/mountpoint/LICENSE \
       https://raw.githubusercontent.com/awslabs/mountpoint-s3/main/LICENSE \
  && curl -fsSL --retry 3 -o /usr/share/licenses/geesefs/LICENSE \
       https://raw.githubusercontent.com/yandex-cloud/geesefs/master/LICENSE \
  && rm -rf \
      /usr/share/doc \
      /usr/share/man \
      /usr/share/info \
      /usr/share/locale \
      /var/lib/apt/lists/* \
      /var/log/* \
      /var/cache/debconf/* \
      /etc/systemd \
      /lib/lsb \
      /lib/udev \
      /usr/lib/`echo $(uname -m)`-linux-gnu/gconv/IBM* \
      /usr/lib/`echo $(uname -m)`-linux-gnu/gconv/EBC* \
  && mkdir -p /usr/share/man/man{1..8}

USER ${DRYCC_UID}
