
# the sidecar_pending tag for local and canary builds only
include $(dir $(lastword $(MAKEFILE_LIST)))../sidecar-tags.mk
GOBUILD=go build -trimpath ${SIDECAR_TAGS}

# A release records this input; it never follows the wall clock.
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct)

.PHONY: all clean build warp_build warp_build_image

all: clean build

clean:
	rm -rf build

# the main is ../../feedbackhost; it is built here since warpctl names an image after its Makefile's directory, and the
# service is feedback (sidecar DESIGN-COMPUTE.md 14.2)
build:
	env GOEXPERIMENT=greenteagc CGO_ENABLED=0 GOOS=linux GOARCH=arm64 ${GOBUILD} -o build/linux/arm64/feedback ../../feedbackhost
	env GOEXPERIMENT=greenteagc CGO_ENABLED=0 GOOS=linux GOARCH=amd64 ${GOBUILD} -o build/linux/amd64/feedback ../../feedbackhost
	env GOEXPERIMENT=greenteagc CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 ${GOBUILD} -o build/darwin/arm64/feedback ../../feedbackhost
	env GOEXPERIMENT=greenteagc CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 ${GOBUILD} -o build/darwin/amd64/feedback ../../feedbackhost

warp_build:
	@echo "warp_build must be run through warpctl build so govulncheck gates image publication." >&2
	@false

warp_build_image:
	@case "${SOURCE_DATE_EPOCH}" in ''|*[!0-9]*) echo "SOURCE_DATE_EPOCH must be a nonnegative Unix timestamp" >&2; exit 1;; esac
	python3 -B ../prepare-runtime-packages.py feedback build/runtime-packages
	docker buildx build --progress=plain \
		--build-context verified-runtime-packages=build/runtime-packages \
		--build-arg warp_env=${WARP_ENV} \
		--build-arg SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH}" \
	--platform linux/arm64/v8,linux/amd64 \
	-t ${WARP_DOCKER_NAMESPACE}/${WARP_DOCKER_IMAGE}:${WARP_DOCKER_VERSION} \
	--no-cache \
	--output type=image,push=true,rewrite-timestamp=true,unpack=false \
	.
