FROM docker.io/library/python@sha256:44cf1793efa7c7a476bb0f2cff81443f4a072c90c1cb127e2924933daa3e8c64

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    MCP_HOST=0.0.0.0 \
    MCP_PORT=8765 \
    MCP_SETTINGS_FILE=/etc/atl-webspell/settings.toml

COPY requirements.lock /tmp/webspell-requirements.lock
RUN python -m pip install --no-cache-dir --require-hashes --only-binary=:all: -r /tmp/webspell-requirements.lock \
    && python -c 'import fastmcp, pypdfium2, trafilatura, webspell' \
    && rm /tmp/webspell-requirements.lock

COPY LICENSE THIRD_PARTY_NOTICES.md /usr/share/doc/webspell/
USER 1000:1000
EXPOSE 8765
ENTRYPOINT ["python", "-u", "-m", "webspell"]
