# The image of the pods in the pool-shared-fs and pool-fs demos. It has
# python3 for the demo tools. It has mkfs.erofs for the pool-shared-fs
# writer, and mkfs.ext4, mkfs.xfs and mkfs.btrfs for the pool-fs writer.
# "demo setup pool-shared-fs" and "demo setup pool-fs" build it as
# localhost/cxl-demo-tools:<sha256 of this file>. Then they import it into
# the nodes as localhost/cxl-demo-tools:demo.
FROM docker.io/library/python:3-alpine
RUN apk add --no-cache erofs-utils e2fsprogs xfsprogs btrfs-progs
