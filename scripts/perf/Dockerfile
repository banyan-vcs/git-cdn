# The performance stack's image: a Go image, which carries the Git the node
# needs (2.45 or later, for reftable repositories and fetch --stdin), with
# the two binaries run.sh builds from the working tree: the node under test
# and the driver. The node here runs as root on a Debian Git, where the
# packaged image runs unprivileged on Alpine's.
ARG BASE=golang:1.27
FROM ${BASE}
COPY git-cdn /usr/local/bin/git-cdn
COPY git-cdn-perf /usr/local/bin/git-cdn-perf
ENV HOME=/root
WORKDIR /work
