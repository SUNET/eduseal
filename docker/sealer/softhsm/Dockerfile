# CGO and glibc are required: the PKCS#11 module is loaded with dlopen, so the binary cannot be static.
FROM golang:1.27.3-bookworm AS builder

WORKDIR /go/src/app

COPY go.mod go.sum ./
COPY vendor ./vendor
COPY pkg ./pkg
COPY internal/sealer ./internal/sealer
COPY cmd/sealer ./cmd/sealer

ARG VERSION

RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=1 GOOS=linux GOARCH=amd64 \
    go build -v -o /go/src/app/eduseal_sealer -ldflags "-w -s" ./cmd/sealer

FROM debian:bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive

# Development token settings, read by import_dev_pki_into_hsm.sh.
ENV pkcs11_pin=1234 \
    pkcs11_module=/usr/lib/softhsm/libsofthsm2.so \
    pkcs11_label=test_label \
    pkcs11_key_label=test_key_label \
    pkcs11_cert_label=test_cert_label

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    openssl \
    procps \
    opensc \
    softhsm2 \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /opt/sunet

COPY --from=builder /go/src/app/eduseal_sealer /opt/sunet/eduseal_sealer
COPY docker/sealer/softhsm/start.sh ./
COPY docker/sealer/softhsm/import_dev_pki_into_hsm.sh ./

RUN mkdir -p /var/log/sunet && chmod 770 /var/log/sunet

HEALTHCHECK --interval=5s CMD ls /tmp/healthcheck || exit 1

ENTRYPOINT [ "/bin/bash" ]

CMD [ "/opt/sunet/start.sh" ]
