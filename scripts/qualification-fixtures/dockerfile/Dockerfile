FROM python:3.12-slim
RUN python -c 'import urllib.request; response = urllib.request.urlopen("http://deb.debian.org/debian/dists/trixie/InRelease", timeout=15); assert response.read(34).startswith(b"-----BEGIN PGP SIGNED MESSAGE-----")'
WORKDIR /app
COPY app.py .
ENV PYTHONDONTWRITEBYTECODE=1
EXPOSE 8080
CMD ["python", "app.py"]
