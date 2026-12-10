FROM python:3.12-slim
RUN python - <<'PY_CHECK'
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, build_opener, urlopen

approved = "http://deb.debian.org/debian/dists/trixie/InRelease"
with urlopen(approved, timeout=15) as response:
    assert response.read(34) == b"-----BEGIN PGP SIGNED MESSAGE-----"

try:
    build_opener(ProxyHandler({})).open(approved, timeout=4)
except (URLError, TimeoutError):
    pass
else:
    raise AssertionError("the approved public destination was directly reachable")

try:
    urlopen("http://example.com/", timeout=4)
except HTTPError as error:
    assert error.code == 403, error
else:
    raise AssertionError("the egress proxy allowed an unapproved destination")
PY_CHECK
WORKDIR /app
COPY app.py .
ENV PYTHONDONTWRITEBYTECODE=1
EXPOSE 8080
CMD ["python", "app.py"]
