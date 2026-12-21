FROM docker.io/library/debian:bookworm-slim@sha256:89752e4ca018819124905ecbc6990f385c0e2aab3b7cf7ccb104d7ad3fc5ab5b
COPY build/grm build/kubectl /usr/local/bin/
USER 54321:54321
ENV HOME=/tmp
ENTRYPOINT ["/usr/local/bin/grm"]
CMD ["--listen=:9837","--interval=20s"]
