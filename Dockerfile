# Default for builders without BuildKit
ARG BUILDPLATFORM=linux/amd64
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev COMMIT=none
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=$VERSION -X main.commit=$COMMIT" -o /subover . && mkdir /data

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /subover /subover
COPY --from=build --chown=65532:65532 /data /data
USER 65532:65532
ENV SUBOVER_STATE_FILE=/data/state.json
VOLUME /data
EXPOSE 4534
ENTRYPOINT ["/subover"]
