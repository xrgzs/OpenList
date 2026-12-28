FROM alpine:edge AS builder
LABEL stage=go-builder
WORKDIR /app/
RUN apk add --no-cache bash curl jq gcc git go musl-dev
COPY go.mod go.sum ./
RUN go mod download
COPY ./ ./
RUN bash build.sh release docker && \
    mkdir -p /app/data && \
    chown 1001:1001 /app/data

FROM gcr.io/distroless/static-debian13:nonroot
LABEL MAINTAINER="OpenList"
ARG USER=openlist
ARG UID=1001
ARG GID=1001

WORKDIR /opt/openlist/

COPY --from=builder --chmod=755 --chown=${UID}:${GID} /app/bin/openlist ./
COPY --from=builder --chown=${UID}:${GID} /app/data ./data

USER ${UID}:${GID}
RUN ["/opt/openlist/openlist", "version"]

VOLUME /opt/openlist/data/
EXPOSE 5244 5245
ENTRYPOINT ["/opt/openlist/openlist"]
CMD ["server", "--no-prefix"]