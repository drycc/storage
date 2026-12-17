ARG CODENAME
ARG DEV_REGISTRY

# csi-driver build stage (reuses the drycc unified go-dev toolchain)
# go is installed at /opt/drycc/go by install-stack; the build stage does not
# go through the init-stack entrypoint, so PATH must be set explicitly.
FROM ${DEV_REGISTRY}/drycc/go-dev AS csi-builder
ENV PATH="/opt/drycc/go/bin:${PATH}"
ARG CSI_VERSION=dev
WORKDIR /src/csi
COPY csi/go.mod csi/go.sum ./
RUN go mod download
COPY csi ./
RUN CGO_ENABLED=0 go build \
      -ldflags "-s -w -X github.com/drycc/storage/csi/driver.Version=${CSI_VERSION}" \
      -o /csi-driver ./cmd/driver

FROM ${DEV_REGISTRY}/drycc/base:${CODENAME}

ARG DRYCC_UID=1001 \
  DRYCC_GID=1001 \
  DRYCC_HOME_DIR=/data \
  RUSTFS_VERSION="1.0.0" \
  OPENTELEMETRY_COLLECTOR_VERSION=0.164.0 \
  MOUNTPOINT_S3_VERSION="1.25.0" \
  GEESEFS_VERSION="0.43.9"

COPY rootfs/etc/otelcol /etc/otelcol
COPY --from=csi-builder /csi-driver /usr/bin/csi-driver

RUN groupadd drycc --gid ${DRYCC_GID} \
  && useradd drycc -u ${DRYCC_UID} -g ${DRYCC_GID} -s /bin/bash -m -d ${DRYCC_HOME_DIR} \
  && install-packages dnsutils fuse3 libfuse2 curl \
  && install-stack rustfs $RUSTFS_VERSION \
  && install-stack opentelemetry-collector $OPENTELEMETRY_COLLECTOR_VERSION \
  && install-stack mountpoint-s3 $MOUNTPOINT_S3_VERSION \
  && install-stack geesefs $GEESEFS_VERSION \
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
