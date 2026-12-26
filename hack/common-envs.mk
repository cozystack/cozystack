# BSD sed requires a backup suffix after -i; GNU sed takes a separate '' as an
# operand, the script, or a file name when -e follows. Ask the sed on PATH
# which one it is: a macOS host often has GNU sed there.
ifneq ($(shell sed --version 2>/dev/null | grep GNU),)
    SED_INPLACE := sed -i
else
    SED_INPLACE := sed -i ''
endif

REGISTRY ?= ghcr.io/cozystack/cozystack

# CACHE_REGISTRY: registry holding the `:buildcache` mode=max cache images that
# `--cache-from`/`--cache-to` read and write (see the cache-args macro below).
# Defaults to $(REGISTRY) so the cache is co-located with the build registry —
# in CI that is the per-CI registry the runners are closest to, keeping cache
# transfers fast and egress-free.
CACHE_REGISTRY ?= $(REGISTRY)

# IMAGE_TAG: build-unique tag pushed for every image. Set by CI to a value
# that does not collide between concurrent builds:
#   * pull-requests.yaml -> pr-<N>-<sha>
#   * tags.yaml          -> <ref_name>           (e.g. v1.5.0)
#   * local              -> dev                  (pushes unless PUSH=0; LOAD=1 defaults PUSH to 0)
IMAGE_TAG ?= dev

# Opt-in extra tags. Workflows set these explicitly; defaults are off so a
# local `make build` never races with CI or accidentally moves :latest.
#   PUBLISH_VERSIONED=1 -> also push :<component-version> (release semantics)
#   PUBLISH_FLOATING=1  -> also push :latest             (release/main only)
PUBLISH_VERSIONED ?= 0
PUBLISH_FLOATING  ?= 0

# WRITE_CACHE=1 enables `--cache-to` (mode=max) to CACHE_REGISTRY/<img>:buildcache.
# Default off: only the serialized main/release cache-warming build writes the
# shared cache ref. PR builds keep it 0 and read-only, so concurrent PR builds
# never race on the cache manifest (the 409 collisions PR #2711 fixed for tags).
WRITE_CACHE ?= 0

# Environment and command line both override these, and an empty value from
# either counts as unset. A variable set on the make command line skips a plain
# assignment, so without `override` an empty PUSH= or LOAD= would reach buildx
# as an empty flag. LOAD=1 loads into the local docker store, so PUSH follows it
# to 0 unless PUSH is set too.
override LOAD := $(or $(strip $(LOAD)),0)
override PUSH := $(or $(strip $(PUSH)),$(if $(filter 1,$(LOAD)),0,1))

# OCI_EXPORT_DIR: when set, build every image to a per-image OCI archive
# (<dir>/<name>.oci.tar) instead of pushing or loading it. Fork PRs use this:
# the unprivileged `pull_request` build carries no registry credentials, so it
# exports the images as workflow artifacts and a privileged `workflow_run` later
# pushes them to the registry BY DIGEST (see .github/workflows/e2e-fork.yaml).
# The image digest is content-addressed and captured via --metadata-file
# regardless of output type, so the values.yaml/.tag refs baked during this
# build match exactly what the privileged run pushes. Setting it forces
# PUSH/LOAD off so buildx emits only the archive — a `--push` alongside the OCI
# --output would attempt an anonymous push and die with `denied` (#3257). The
# `override` keeps that true for a PUSH=1 or LOAD=1 on the make command line.
OCI_EXPORT_DIR ?=
ifneq ($(strip $(OCI_EXPORT_DIR)),)
    override PUSH := 0
    override LOAD := 0
endif

BUILDER ?=
# Published images are amd64+arm64 by default, so a build on either
# architecture cannot publish an image the other one cannot run. LOAD=1 builds
# the host architecture only: the classic docker image store cannot load a
# multi-platform index. Set PLATFORM explicitly to build anything else.
DEFAULT_PLATFORMS := linux/amd64,linux/arm64
PLATFORM ?= $(if $(filter 1,$(LOAD)),,$(DEFAULT_PLATFORMS))
BUILDX_EXTRA_ARGS ?=
COZYSTACK_VERSION = $(patsubst v%,%,$(shell git describe --tags --match 'v*'))

# SBOM=1 attaches an SPDX SBOM and a SLSA provenance statement to every image
# as BuildKit attestations, in one attestation manifest per platform. The
# pushed ref then names an index of the image and that manifest, not the image
# itself, which hack/stitch-multiarch.sh and hack/verify-multiarch.sh both
# handle. Attestations need the docker-container buildx driver. The scanner is
# pinned by digest like every other build input, where --sbom=true would pull
# a floating tag. Renovate bumps the version and the digest together, through
# the manager in .github/renovate.json that reads the SBOM_SCANNER line below.
#
# The provenance is mode=min: build times, the build platform, the frontend
# and BuildKit version, nothing of the build arguments or secrets, so it can
# ride every release image. Without SBOM=1 provenance stays off: the default
# docker driver cannot attach it, and it would turn every PR image into an
# index for nothing that reads it.
SBOM ?= 0
SBOM_SCANNER ?= docker.io/docker/buildkit-syft-scanner:1.12.0@sha256:ae4f3b554449e7e25548e7d8ccc029d17357348e30c6e3df01b92bc93654d6a9
# Variables, because the commas would split the arguments of $(if) below.
SBOM_ATTEST := --attest type=sbom,generator=$(SBOM_SCANNER)
PROVENANCE_ATTEST := --attest type=provenance,mode=min

BUILDX_ARGS := --push=$(PUSH) --load=$(LOAD) \
  --label org.opencontainers.image.source=https://github.com/cozystack/cozystack \
  $(if $(filter 1,$(SBOM)),$(SBOM_ATTEST) $(PROVENANCE_ATTEST),--provenance=false) \
  $(if $(strip $(BUILDER)),--builder=$(BUILDER)) \
  $(if $(strip $(PLATFORM)),--platform=$(PLATFORM)) \
  $(BUILDX_EXTRA_ARGS)

# image-tags <repo> <versioned-tag>
# Expands to one or more `--tag` flags for `docker buildx build`:
#   - always:                 :$(IMAGE_TAG)        (build-unique handle)
#   - if PUBLISH_VERSIONED=1: :<versioned-tag>     (skipped when arg2 is empty
#                                                  or equals IMAGE_TAG)
#   - if PUBLISH_FLOATING=1:  :latest
# Consumers reference images by digest, so the build-unique tag is enough
# for cluster-side pulls; the versioned and floating tags exist for human
# discoverability and downstream tooling on releases.
# When OCI_EXPORT_DIR is set it also appends a per-image `--output type=oci`
# (via the oci-output macro) so the build writes <dir>/<name>.oci.tar (the tag
# becomes the archive's image name). Every package's buildx call routes its tags
# through this macro, so this is the single point that turns the whole build into
# an artifact-export build — except recipes that bypass image-tags, which must
# call oci-output directly (see #3257).

# comma emits a literal comma inside the lazily-expanded macros below
# (oci-output, cache-args) without make mis-reading it as an $(if …)/$(call …)
# argument separator. Defined here, above its first user, so it is unambiguously
# in scope wherever those macros are $(call)ed from a recipe.
comma := ,

# oci-output <image-name> — when OCI_EXPORT_DIR is set, expands to a per-image
# `--output type=oci,dest=<dir>/<name>.oci.tar`; empty otherwise. EVERY buildx
# call reachable from a fork build that produces a published image must include
# this — via image-tags, or directly for recipes that bypass image-tags (#3257).
# A missing archive is caught loudly by the fork build's `if-no-files-found:
# error` upload. A build whose result never leaves the runner must not: the
# fork e2e pushes every archive it finds as an image. The Kairos worker
# images export nothing: a worker pulls its disk by a tag that only a push
# publishes (docs/agents/image-refs.md).
oci-output = $(if $(strip $(OCI_EXPORT_DIR)), --output type=oci$(comma)dest=$(OCI_EXPORT_DIR)/$(subst /,-,$(1)).oci.tar)

# image-tags <image-name> [<versioned-tag>] — the --tag/--output flags for one
# image. Under OCI_EXPORT_DIR the versioned/floating tags are suppressed: a
# multi-`--tag` `--output type=oci` build writes every ref into the archive's
# index.json, and `skopeo copy oci-archive:<f>` then refuses it ("more than one
# image in oci"). PUBLISH_* are 0 on fork PRs (the only export case today), so
# this is belt-and-suspenders for that trap.
#
# PUSHED_TAGS_LOG=<file> appends every pushed <repo>:<tag> to <file>, one per
# line. hack/stitch-multiarch.sh moves exactly those tags onto the multi-arch
# index; no ref in the tree names a versioned tag, so this is how it learns
# one was pushed. The append happens when the recipe is expanded, `make -n`
# included, and is skipped when the build pushes nothing (PUSH other than 1, or
# OCI_EXPORT_DIR).
image-tag-refs = $(REGISTRY)/$(1):$(IMAGE_TAG)$(if $(strip $(OCI_EXPORT_DIR)),,$(if $(filter 1,$(PUBLISH_VERSIONED)),$(if $(filter-out $(IMAGE_TAG),$(strip $(2))), $(REGISTRY)/$(1):$(strip $(2))))$(if $(filter 1,$(PUBLISH_FLOATING)), $(REGISTRY)/$(1):latest))

define image-tags
$(foreach r,$(call image-tag-refs,$(1),$(2)),--tag $(r))$(call oci-output,$(1))$(if $(and $(strip $(PUSHED_TAGS_LOG)),$(filter 1,$(PUSH)),$(if $(strip $(OCI_EXPORT_DIR)),,1)),$(shell printf '%s\n' $(call image-tag-refs,$(1),$(2)) >>'$(PUSHED_TAGS_LOG)'))
endef

# cache-args <image-name>
# Expands to buildx cache flags for one image:
#   --cache-from is always emitted (a missing cache 404s harmlessly -> cold build)
#   --cache-to is emitted only when WRITE_CACHE=1 (main/release), writing mode=max
#     so ALL stages are cached -- including the multistage `builder` layers that
#     `--cache-to type=inline` could never export. oci-mediatypes + image-manifest
#     keep the cache manifest portable across registries (OCIR/ghcr/ECR).
#     ignore-error: OCIR refuses a blob upload now and then, and a lost cache
#     write should cost the next build time, not fail this one.
# CACHE_TAG lets a build for another platform keep a cache of its own
# (buildcache-arm64) instead of overwriting the amd64 one with every write.
# CACHE_FROM_TAGS lists every cache a build imports; a release line imports its
# own as well as main's, since main's Dockerfiles drift away from the line's.
# $(comma) (defined above) escapes the literal commas in the --cache-to value so
# make does not mis-parse them as $(if ...) argument separators.
CACHE_TAG ?= buildcache
CACHE_FROM_TAGS ?= $(CACHE_TAG)
cache-args = $(foreach t,$(CACHE_FROM_TAGS),--cache-from type=registry$(comma)ref=$(CACHE_REGISTRY)/$(1):$(t))$(if $(filter 1,$(WRITE_CACHE)), --cache-to type=registry$(comma)ref=$(CACHE_REGISTRY)/$(1):$(CACHE_TAG)$(comma)mode=max$(comma)oci-mediatypes=true$(comma)image-manifest=true$(comma)ignore-error=true)

ifeq ($(COZYSTACK_VERSION),)
    $(shell git remote add upstream https://github.com/cozystack/cozystack.git || true)
    $(shell git fetch upstream --tags)
    COZYSTACK_VERSION = $(patsubst v%,%,$(shell git describe --tags --match 'v*'))
endif

# Go module fetches in image builds. IMAGE_GOPROXY reaches every Go builder
# stage as the GOPROXY build arg, which a stage sees only once it declares
# `ARG GOPROXY`. The pipe falls back to direct on any proxy error; Go's default
# comma does so only on a 404 or 410, so an HTTP/2 stream reset from
# proxy.golang.org fails the build. A module hosted in git can only be fetched
# directly where the stage has git, which the alpine golang images lack; there
# the retry around `go mod download` is the only cover. The value is not read
# from the host's GOPROXY: a mirror on localhost or a file:// proxy is
# unreachable from inside buildkit.
IMAGE_GOPROXY ?= https://proxy.golang.org|direct
BUILDX_ARGS += --build-arg 'GOPROXY=$(IMAGE_GOPROXY)'
