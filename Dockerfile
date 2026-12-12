FROM golang:1.27-bookworm AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/wayfinder-agent ./cmd/wayfinder-agent
RUN mkdir -p /out/rootfs/host/proc

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/wayfinder-agent /wayfinder-agent
COPY --from=builder /out/rootfs/host/proc /host/proc
COPY config.example.json /etc/wayfinder/config.json

USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/wayfinder-agent"]
