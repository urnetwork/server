
# the sidecar_pending tag for local and canary builds only
include $(dir $(lastword $(MAKEFILE_LIST)))../sidecar-tags.mk
# go build takes only its last -tags, so sidecar_stage2 joins the list there is
include enrollment.mk
ifeq ($(API_ENROLLMENT),open)
SIDECAR_TAGS := -tags $(if $(SIDECAR_TAGS),$(lastword $(SIDECAR_TAGS))$(shell printf ,))sidecar_stage2
else ifneq ($(API_ENROLLMENT),closed)
$(error enrollment.mk: API_ENROLLMENT is "$(API_ENROLLMENT)", neither open nor closed)
endif
GOBUILD=go build -trimpath ${SIDECAR_TAGS}

# A release records this input; it never follows the wall clock.
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct)

.PHONY: all clean build warp_build warp_build_image

all: clean build

clean:
	rm -rf build

build:
	env GOEXPERIMENT=greenteagc CGO_ENABLED=0 GOOS=linux GOARCH=arm64 ${GOBUILD} -o build/linux/arm64/api
	env GOEXPERIMENT=greenteagc CGO_ENABLED=0 GOOS=linux GOARCH=amd64 ${GOBUILD} -o build/linux/amd64/api
	./check-enrollment.sh build/linux/arm64/api build/linux/amd64/api

warp_build:
	@echo "warp_build must be run through warpctl build so govulncheck gates image publication." >&2
	@false

warp_build_image:
	@case "${SOURCE_DATE_EPOCH}" in ''|*[!0-9]*) echo "SOURCE_DATE_EPOCH must be a nonnegative Unix timestamp" >&2; exit 1;; esac
	./check-enrollment.sh build/linux/arm64/api build/linux/amd64/api
	python3 -B ../prepare-runtime-packages.py api build/runtime-packages
	docker buildx build --progress=plain \
		--build-context verified-runtime-packages=build/runtime-packages \
		--build-arg warp_env=${WARP_ENV} \
		--build-arg SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH}" \
		--platform linux/arm64/v8,linux/amd64 \
		-t ${WARP_DOCKER_NAMESPACE}/${WARP_DOCKER_IMAGE}:${WARP_DOCKER_VERSION} \
		--metadata-file build/image-metadata.json \
		--provenance=mode=max \
		--sbom=true \
		--no-cache \
		--output type=image,push=true,rewrite-timestamp=true,unpack=false \
		.
