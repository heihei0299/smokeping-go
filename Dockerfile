# syntax=docker/dockerfile:1

# --- build stage -----------------------------------------------------------
FROM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/smokeping ./cmd/smokeping

# --- runtime stage ---------------------------------------------------------
FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 smokeping \
 && mkdir -p /var/lib/smokeping \
 && chown smokeping:smokeping /var/lib/smokeping \
 && chmod 700 /var/lib/smokeping
COPY --from=build /out/smokeping /usr/local/bin/smokeping
COPY --from=build /src/LICENSE /src/COPYRIGHT /src/web/THIRD_PARTY_LICENSES.md /usr/share/doc/smokeping-go/
COPY deploy/config.yaml /etc/smokeping/config.yaml
RUN chmod 0644 /etc/smokeping/config.yaml
USER smokeping
EXPOSE 8080
VOLUME ["/var/lib/smokeping"]
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
  CMD wget -q -O /dev/null http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/smokeping"]
CMD ["serve", "--config", "/etc/smokeping/config.yaml"]
