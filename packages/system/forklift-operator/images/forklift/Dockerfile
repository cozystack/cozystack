# syntax=docker/dockerfile:1.28@sha256:bb22d9815c728170f72750f4e5b0d672e06176142e1d602c7e66c050100b7e5b
#
# Re-hosts of the Forklift images that run on every cluster with VM import
# enabled. Upstream publishes them only under the rolling release-<x.y> tag,
# rebuilt daily, and quay.io collects each digest the tag moves off, so a
# quay.io digest pinned in the tree stops resolving within weeks. Built here,
# the digest lives in the Cozystack registry for as long as the release that
# pins it. One stage per image; `make image` builds each with --target.
ARG FORKLIFT_CHANNEL

FROM quay.io/kubev2v/forklift-controller:${FORKLIFT_CHANNEL} AS forklift-controller

FROM quay.io/kubev2v/forklift-api:${FORKLIFT_CHANNEL} AS forklift-api

FROM quay.io/kubev2v/forklift-validation:${FORKLIFT_CHANNEL} AS forklift-validation

FROM quay.io/kubev2v/populator-controller:${FORKLIFT_CHANNEL} AS forklift-populator-controller

FROM quay.io/kubev2v/forklift-ova-proxy:${FORKLIFT_CHANNEL} AS forklift-ova-proxy

FROM quay.io/kubev2v/forklift-operator:${FORKLIFT_CHANNEL} AS forklift-operator
