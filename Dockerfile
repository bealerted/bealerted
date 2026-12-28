# Images of bealerted, by default, and of the services that go with it:
#
#   make image
#   docker build -t ba-dashboard --target ba-dashboard --build-arg VERSION=... .
#
# docker-bake.hcl has the list of the images.
#
# The build stage runs on the platform of the machine and compiles for the others, so no
# emulation is needed.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
RUN export GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} && \
    make build licenses VERSION="$VERSION" && mkdir /state

# No shell and no package manager. It has the certificate authorities.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS base

USER 65532:65532

FROM base AS ba-dashboard

ARG VERSION=dev
LABEL org.opencontainers.image.title="ba-dashboard" \
      org.opencontainers.image.description="Web page with the alerts of one or several bealerted" \
      org.opencontainers.image.url="https://bealerted.github.io/docs/ba-dashboard.html" \
      org.opencontainers.image.source="https://github.com/bealerted/bealerted" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later" \
      org.opencontainers.image.version="$VERSION"

COPY --from=build /src/bin/ba-dashboard /usr/bin/
COPY --from=build /src/LICENSE /src/bin/THIRD_PARTY_LICENSES.ba-utils /usr/share/doc/ba-dashboard/
# The audit log. A new volume takes this owner.
COPY --from=build --chown=65532:65532 /state /var/lib/ba-dashboard

WORKDIR /var/lib/ba-dashboard
EXPOSE 8881
ENTRYPOINT ["/usr/bin/ba-dashboard"]
CMD ["run", "--config", "/etc/ba-dashboard/ba-dashboard.yml"]

FROM base AS ba-display

ARG VERSION=dev
LABEL org.opencontainers.image.title="ba-display" \
      org.opencontainers.image.description="Screens, widgets and images with the alerts of one or several bealerted" \
      org.opencontainers.image.url="https://bealerted.github.io/docs/ba-display.html" \
      org.opencontainers.image.source="https://github.com/bealerted/bealerted" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later" \
      org.opencontainers.image.version="$VERSION"

COPY --from=build /src/bin/ba-display /usr/bin/
COPY --from=build /src/LICENSE /src/bin/THIRD_PARTY_LICENSES.ba-utils /usr/share/doc/ba-display/

EXPOSE 8882
ENTRYPOINT ["/usr/bin/ba-display"]
CMD ["run", "--config", "/etc/ba-display/ba-display.yml"]

FROM base AS ba-incident

ARG VERSION=dev
LABEL org.opencontainers.image.title="ba-incident" \
      org.opencontainers.image.description="Log of the response to the incidents of one or several bealerted" \
      org.opencontainers.image.url="https://bealerted.github.io/docs/ba-incident.html" \
      org.opencontainers.image.source="https://github.com/bealerted/bealerted" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later" \
      org.opencontainers.image.version="$VERSION"

COPY --from=build /src/bin/ba-incident /usr/bin/
COPY --from=build /src/LICENSE /src/bin/THIRD_PARTY_LICENSES.ba-utils /usr/share/doc/ba-incident/
# The SQLite database. A new volume takes this owner. The directory of the backups is not in the
# image: without its volume, they would be lost with the container.
COPY --from=build --chown=65532:65532 /state /var/lib/ba-incident
# A backup is first a temporary file, and the rest of the system can be read-only.
ENV TMPDIR=/var/lib/ba-incident

WORKDIR /var/lib/ba-incident
EXPOSE 8883
ENTRYPOINT ["/usr/bin/ba-incident"]
CMD ["run", "--config", "/etc/ba-incident/ba-incident.yml"]

FROM base AS ba-status

ARG VERSION=dev
LABEL org.opencontainers.image.title="ba-status" \
      org.opencontainers.image.description="Status page of the products, from the alerts of one or several bealerted" \
      org.opencontainers.image.url="https://bealerted.github.io/docs/ba-status.html" \
      org.opencontainers.image.source="https://github.com/bealerted/bealerted" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later" \
      org.opencontainers.image.version="$VERSION"

COPY --from=build /src/bin/ba-status /usr/bin/
COPY --from=build /src/LICENSE /src/bin/THIRD_PARTY_LICENSES.ba-utils /usr/share/doc/ba-status/
# The corrections and the subscriptions. A new volume takes this owner.
COPY --from=build --chown=65532:65532 /state /var/lib/ba-status

WORKDIR /var/lib/ba-status
EXPOSE 8884
ENTRYPOINT ["/usr/bin/ba-status"]
CMD ["run", "--config", "/etc/ba-status/ba-status.yml"]

FROM base AS ba-inventory

ARG VERSION=dev
LABEL org.opencontainers.image.title="ba-inventory" \
      org.opencontainers.image.description="Versions of the services that run, with their updates and known vulnerabilities" \
      org.opencontainers.image.url="https://bealerted.github.io/docs/ba-inventory.html" \
      org.opencontainers.image.source="https://github.com/bealerted/bealerted" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later" \
      org.opencontainers.image.version="$VERSION"

COPY --from=build /src/bin/ba-inventory /usr/bin/
COPY --from=build /src/LICENSE /src/bin/THIRD_PARTY_LICENSES.ba-utils /usr/share/doc/ba-inventory/
# What the last report told. A new volume takes this owner.
COPY --from=build --chown=65532:65532 /state /var/lib/ba-inventory

WORKDIR /var/lib/ba-inventory
EXPOSE 8885
ENTRYPOINT ["/usr/bin/ba-inventory"]
CMD ["run", "--config", "/etc/ba-inventory/ba-inventory.yml"]

FROM base AS ba-action

ARG VERSION=dev
LABEL org.opencontainers.image.title="ba-action" \
      org.opencontainers.image.description="Actions that run when alerts and metrics meet conditions" \
      org.opencontainers.image.url="https://bealerted.github.io/docs/ba-action.html" \
      org.opencontainers.image.source="https://github.com/bealerted/bealerted" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later" \
      org.opencontainers.image.version="$VERSION"

# There is no shell: the README tells how to add programs for the commands.
COPY --from=build /src/bin/ba-action /usr/bin/
COPY --from=build /src/LICENSE /src/bin/THIRD_PARTY_LICENSES.ba-utils /usr/share/doc/ba-action/
# The runs. A new volume takes this owner.
COPY --from=build --chown=65532:65532 /state /var/lib/ba-action

WORKDIR /var/lib/ba-action
EXPOSE 8886
ENTRYPOINT ["/usr/bin/ba-action"]
CMD ["run", "--config", "/etc/ba-action/ba-action.yml"]

# The last one is the default.
FROM base AS bealerted

ARG VERSION=dev
LABEL org.opencontainers.image.title="bealerted" \
      org.opencontainers.image.description="Open source alerting for Prometheus, VictoriaMetrics and VictoriaLogs" \
      org.opencontainers.image.url="https://bealerted.github.io" \
      org.opencontainers.image.source="https://github.com/bealerted/bealerted" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later" \
      org.opencontainers.image.version="$VERSION"

# ba-tool checks the files before a start, and manages the bealerted that runs.
COPY --from=build /src/bin/bealerted /src/bin/ba-tool /usr/bin/
COPY --from=build /src/LICENSE /src/bin/THIRD_PARTY_LICENSES /src/bin/THIRD_PARTY_LICENSES.ba-utils /usr/share/doc/bealerted/
# The state is in "data" by default. A new volume takes this owner.
COPY --from=build --chown=65532:65532 /state /var/lib/bealerted

WORKDIR /var/lib/bealerted
EXPOSE 8880
ENTRYPOINT ["/usr/bin/bealerted"]
