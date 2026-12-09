SHORT_NAME := storage
IMAGE_PREFIX ?= drycc
# podman development environment variables
REPO_PATH := github.com/drycc/${SHORT_NAME}
DEV_ENV_IMAGE := ${DEV_REGISTRY}/drycc/go-dev
DEV_ENV_WORK_DIR := /workspace
DEV_ENV_PREFIX := podman run --env CGO_ENABLED=0 --rm -v ${CURDIR}:${DEV_ENV_WORK_DIR} -w ${DEV_ENV_WORK_DIR}
DEV_ENV_CMD := ${DEV_ENV_PREFIX} ${DEV_ENV_IMAGE}
DRYCC_REGISTRY ?= ${DEV_REGISTRY}

SHELL_SCRIPTS = $(wildcard _tests/*.sh)

include versioning.mk

all: podman-build podman-push

test: test-style podman-build
	STORAGE_IMAGE=${IMAGE} _tests/test.sh

test-style:
	${DEV_ENV_CMD} shellcheck $(SHELL_SCRIPTS)

csi-go-test:
	${DEV_ENV_CMD} sh -c 'cd csi && go test ./...'

csi-go-lint:
	${DEV_ENV_CMD} sh -c 'cd csi && golangci-lint run -v --timeout=20m'

# Keep test and lint in one container so lint reuses the Go module/build caches.
csi-go-check:
	${DEV_ENV_CMD} sh -c 'cd csi && go test ./... && golangci-lint run -v --timeout=20m'

podman-build:
	# build the main image
	podman build --build-arg CODENAME=${CODENAME} --build-arg DEV_REGISTRY=${DEV_REGISTRY} --build-arg CSI_VERSION=${VERSION} -t ${IMAGE} .
	podman tag ${IMAGE} ${MUTABLE_IMAGE}

podman-buildx:
	podman buildx build --build-arg CODENAME=${CODENAME} --build-arg DEV_REGISTRY=${DEV_REGISTRY} --build-arg CSI_VERSION=${VERSION} --platform ${PLATFORM} -t ${IMAGE} . --push

deploy: podman-build podman-push

.PHONY: all test podman-build deploy csi-go-check
