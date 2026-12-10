FROM golang:1.27.1-alpine AS certificates

FROM scratch
ARG TARGETARCH
COPY --from=certificates /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --chmod=755 bin/aact-polyrepo-linux-${TARGETARCH} /aact-polyrepo
COPY LICENSE THIRD_PARTY_NOTICES.md /
ENTRYPOINT ["/aact-polyrepo"]
