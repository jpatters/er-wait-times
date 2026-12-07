FROM golang:1.21-bookworm AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -o ermon .


# A Debian base rather than Alpine: the browser helper's Chromium build needs
# glibc and the packages that `patchright install --with-deps` installs from apt.
FROM node:22-bookworm-slim
LABEL org.opencontainers.image.source https://github.com/jpatters/er-wait-times

RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tzdata cron \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /root/

COPY scraper/package.json /root/scraper/package.json
RUN cd /root/scraper \
 && npm install --omit=dev \
 && npx patchright install --with-deps chromium \
 && rm -rf /var/lib/apt/lists/*

COPY scraper/browser.js /root/scraper/browser.js
COPY --from=builder /app/ermon /root/ermon

# Chrome keeps the bot manager's session cookie here, so it must survive between
# runs: that continuity is what stops every hourly run looking like a new robot.
ENV PROFILE_DIR=/root/.chrome-profile
VOLUME /root/.chrome-profile

# The hospitals are scraped 15 minutes apart: back-to-back requests from the
# same browser session failed far more often at the site's bot manager.
# Debian's cron starts jobs with an empty environment, so the container's
# variables (DB_*, PROFILE_DIR) are saved at startup and loaded by the job.
RUN printf '%s\n' \
  'SHELL=/bin/sh' \
  'PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin' \
  '0 * * * * root . /root/container.env && cd /root && /root/ermon QEH >> /proc/1/fd/1 2>> /proc/1/fd/2' \
  '15 * * * * root . /root/container.env && cd /root && /root/ermon PCH >> /proc/1/fd/1 2>> /proc/1/fd/2' \
  > /etc/cron.d/ermon \
 && chmod 0644 /etc/cron.d/ermon

EXPOSE 8081
CMD ["sh", "-c", "umask 077 && export -p > /root/container.env && exec cron -f"]
