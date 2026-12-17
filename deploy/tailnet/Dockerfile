# headscale and MCC's tailnet broker in one image (README.md). Build from the repository
# root: docker build -f deploy/tailnet/Dockerfile .
FROM golang:1.26-bookworm AS broker
WORKDIR /src/agent
COPY agent/go.mod agent/go.sum ./
RUN go mod download
COPY agent/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags=-s -o /out/mcc-tailnet-broker ./cmd/mcc-tailnet-broker

FROM debian:bookworm-slim
ARG HEADSCALE_VERSION=0.29.8
ARG TARGETARCH=amd64
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl \
	&& rm -rf /var/lib/apt/lists/* \
	&& case "$TARGETARCH" in \
		amd64) sum=4f55dc066924bdc234a4b300c7330df4fbd89d42ba180176b6335d4a3c19759b ;; \
		arm64) sum=0b02e6f23e0fc3cbe679f9fd3abf9933f6c579e1cb7fca94e2d921d15948b755 ;; \
		*) echo "no headscale checksum for $TARGETARCH" >&2; exit 1 ;; \
	esac \
	&& curl -fsSLo /usr/local/bin/headscale \
		"https://github.com/juanfont/headscale/releases/download/v${HEADSCALE_VERSION}/headscale_${HEADSCALE_VERSION}_linux_${TARGETARCH}" \
	&& echo "$sum  /usr/local/bin/headscale" | sha256sum -c - \
	&& chmod 755 /usr/local/bin/headscale
COPY --from=broker /out/mcc-tailnet-broker /usr/local/bin/mcc-tailnet-broker
COPY deploy/tailnet/config.template.yaml deploy/tailnet/policy.hujson /etc/headscale/
COPY deploy/tailnet/start.sh /usr/local/bin/start.sh
# headscale: tailscale clients (Railway: a TCP proxy). The broker: the control plane (HTTPS).
EXPOSE 8080 8090
# Not $PORT: a platform that sets it (Railway does, to 8080) would put the broker on headscale's port.
ENV BROKER_LISTEN=:8090
# Keep /var/lib/headscale on a volume (docker run -v, or a Railway volume: Railway refuses VOLUME).
CMD ["/usr/local/bin/start.sh"]
