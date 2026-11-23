# fake-cxl-pool: build the server (host), the client (host and VMs), the
# DRA pool controller (VMs or a cluster) and cxl-numa-place (host: the NUMA
# placement of the device backing files).
#
#   make            build bin/fake-cxl-pool-server, bin/fake-cxl-pool-client,
#                   bin/fake-cxl-pool-controller and bin/cxl-numa-place
#   make image      build the image of the controller (Dockerfile) with docker
#                   and save it to bin/fake-cxl-pool-controller-image.tar

GO      ?= go
PKG     := github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool
BINDIR  := bin
# The client and the controller run in the VMs, so build them static.
CLIENT_ENV := CGO_ENABLED=0 GOARCH=amd64
DOCKER  ?= docker
# The image of the controller has two tags: CONTROLLER_IMAGE and the first
# 12 hex digits of the sha256 of the controller binary. "make image" saves
# the image with both tags and writes the second one to
# CONTROLLER_IMAGE_REF.
CONTROLLER_IMAGE_NAME ?= localhost/fake-cxl-pool-controller
CONTROLLER_IMAGE      ?= $(CONTROLLER_IMAGE_NAME):testing
CONTROLLER_IMAGE_TAR  := $(BINDIR)/fake-cxl-pool-controller-image.tar
CONTROLLER_IMAGE_REF  := $(BINDIR)/fake-cxl-pool-controller-image.ref

all: $(BINDIR)/fake-cxl-pool-server $(BINDIR)/fake-cxl-pool-client $(BINDIR)/fake-cxl-pool-controller \
	$(BINDIR)/cxl-numa-place

$(BINDIR)/fake-cxl-pool-server: FORCE
	$(GO) build -o $@ $(PKG)/cmd/fake-cxl-pool-server

$(BINDIR)/fake-cxl-pool-client: FORCE
	$(CLIENT_ENV) $(GO) build -o $@ $(PKG)/cmd/fake-cxl-pool-client

$(BINDIR)/fake-cxl-pool-controller: FORCE
	$(CLIENT_ENV) $(GO) build -o $@ $(PKG)/cmd/fake-cxl-pool-controller

# Static and without cgo, like the binaries that run in the VMs.
$(BINDIR)/cxl-numa-place: FORCE
	CGO_ENABLED=0 $(GO) build -o $@ $(PKG)/cmd/cxl-numa-place

image: $(BINDIR)/fake-cxl-pool-controller
	@set -e; ref=$(CONTROLLER_IMAGE_NAME):$$(sha256sum $< | cut -c1-12); \
	$(DOCKER) build -q -t $(CONTROLLER_IMAGE) -t $$ref . >/dev/null; \
	$(DOCKER) save -o $(CONTROLLER_IMAGE_TAR) $(CONTROLLER_IMAGE) $$ref; \
	echo $$ref > $(CONTROLLER_IMAGE_REF); \
	echo "$(CONTROLLER_IMAGE_TAR): $(CONTROLLER_IMAGE) $$ref"

clean:
	rm -rf $(BINDIR)

.PHONY: all image clean FORCE
FORCE:
