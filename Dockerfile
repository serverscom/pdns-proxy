# Built by GoReleaser, which puts the pdns-proxy binary in the build context.
# distroless/static has CA certificates and a nonroot user.
FROM gcr.io/distroless/static-debian12:nonroot

COPY pdns-proxy /pdns-proxy

EXPOSE 8081
USER 65532:65532
ENTRYPOINT ["/pdns-proxy"]
