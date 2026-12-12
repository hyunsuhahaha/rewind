# Build context must contain generated eBPF objects (make generate) and the
# built dashboard (make web): the image does not need a kernel at build time.
FROM golang:1.22-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/rewind ./cmd/rewind

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/rewind /rewind
# eBPF needs CAP_BPF + CAP_PERFMON; the chart grants capabilities, not privileged mode.
USER 0
ENTRYPOINT ["/rewind"]
CMD ["agent", "--bundle-dir", "/var/lib/rewind/bundles", "--listen", "0.0.0.0:9090"]
