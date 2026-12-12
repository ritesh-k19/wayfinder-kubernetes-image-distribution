# Container image for the Wayfinder OCI registry.
#
# The registry is a stdlib-only Go program, so it cross-compiles to a fully
# static binary and the image needs no libc. That is what lets us use `scratch`
# here: building this image pulls no base image at all, which keeps the Kind
# demo self-contained and offline-friendly.
#
# Build from the repository root:
#   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
#     -o wayfinder-registry ./cmd/wayfinder-registry
#   docker build -f cmd/wayfinder-registry/Dockerfile -t wayfinder-registry:dev .
#
# The binary must sit in the build context root, because the cross-compiled
# executable cannot live inside cmd/wayfinder-registry/ without colliding with
# this file's own directory in some build front-ends.
FROM scratch

COPY wayfinder-registry /wayfinder-registry

# Listen on all interfaces: inside a container, 127.0.0.1 is only the
# container's own loopback and would be unreachable from the Kind nodes.
EXPOSE 5000

# The content store is a named volume so tagged content survives a restart.
# Without it, every recreate would re-seed the fixture and lose any content
# that had been fetched from peers.
VOLUME /var/lib/wayfinder/content

ENTRYPOINT ["/wayfinder-registry"]
CMD ["-listen", "0.0.0.0:5000", "-root", "/var/lib/wayfinder/content", "-seed-fixture"]
