FROM docker.io/library/python@sha256:44cf1793efa7c7a476bb0f2cff81443f4a072c90c1cb127e2924933daa3e8c64
COPY --chmod=0755 railpack mise mise-proxy.py prepare /usr/local/bin/
ENV PATH=/usr/local/bin:/usr/bin:/bin
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/prepare"]
