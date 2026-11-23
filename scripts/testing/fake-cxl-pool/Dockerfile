# The image of fake-cxl-pool-controller, the pool controller that
# deploy/fake-cxl-pool-controller.yaml runs. It holds only the static
# binary that "make" builds in bin/, and runs it as nobody. .dockerignore
# keeps the rest of this directory out of the build context.
FROM scratch
COPY bin/fake-cxl-pool-controller /fake-cxl-pool-controller
USER 65534:65534
ENTRYPOINT ["/fake-cxl-pool-controller"]
