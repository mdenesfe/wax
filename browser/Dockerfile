# The browser that shows Instagram's sign-in page inside the admin
# interface. wax drives it over the DevTools protocol on port 9222, which has
# no authentication: never publish that port.
FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends chromium chromium-sandbox xvfb xauth socat tini ca-certificates fonts-liberation fonts-noto-core \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --create-home browser
COPY start.sh /usr/local/bin/start-browser
USER browser
EXPOSE 9222
ENTRYPOINT ["tini", "-g", "--", "/usr/local/bin/start-browser"]
