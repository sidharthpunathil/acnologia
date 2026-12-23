# syntax=docker/dockerfile:1
# The build stages run on the builder's own platform and Go cross compiles,
# so a multi-arch image (linux/amd64 and linux/arm64) needs no emulation.
FROM --platform=$BUILDPLATFORM node:22-alpine AS web
WORKDIR /src/web
RUN corepack enable && corepack prepare pnpm@10.24.0 --activate
COPY web/package.json web/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ ./
RUN mkdir -p ../server/internal/webui && pnpm build

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS server
WORKDIR /src/server
COPY server/go.mod server/go.sum ./
RUN go mod download
COPY server/ ./
ARG TARGETOS TARGETARCH
# Compile every package now, against the repository's copies of the docs
# and the dashboard placeholder, while the web stage builds the dashboard:
# BuildKit runs the two stages side by side. The final build below then only
# recompiles the three packages that embed files and links, and a change to
# web/ or docs/ alone reuses this layer. No cache mounts: Railway refuses
# ids it did not name, and this layer is in the registry cache anyway.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /dev/null ./cmd/acnologia
COPY --from=web /src/server/internal/webui/dist ./internal/webui/dist
COPY docs/llms.txt ./internal/llmstxt/llms.txt
COPY docs/llms-full.txt ./internal/llmstxt/llms-full.txt
COPY README.md ./internal/docsmd/files/overview.md
COPY docs/architecture.md docs/flows.md docs/security.md docs/configuration.md docs/api.md docs/cli.md docs/sdks.md docs/providers.md docs/development.md docs/deploy.md docs/deploy-railway.md docs/deploy-vps.md docs/mcp-oauth.md docs/oauth-credentials.md docs/errors.md ./internal/docsmd/files/
COPY docs/screenshots/*.png docs/brand/logo.png ./internal/docsmd/assets/
# VERSION changes on every build, so it is declared only here: declared above,
# it would invalidate the compile layer too.
ARG VERSION=docker
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /acnologia ./cmd/acnologia \
    && mkdir -p /data-empty

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=server /acnologia /acnologia
# distroless nonroot is uid 65532; the data dir must be writable by it.
COPY --from=server --chown=65532:65532 /data-empty /data
# No ACNOLOGIA_ADDR here: unset, the server binds 0.0.0.0:$PORT when the
# host injects PORT (Railway does) and :8080 otherwise. No VOLUME either:
# Railway refuses images that declare one and mounts its own at /data, and
# docker compose names its volume itself.
ENV ACNOLOGIA_DATA_DIR=/data
EXPOSE 8080
# Hosts that mount a root-owned disk with no way to change the run user
# (Render) build with --build-arg ACNOLOGIA_IMAGE_USER=root. Everyone else
# keeps the distroless nonroot user.
ARG ACNOLOGIA_IMAGE_USER=nonroot
USER ${ACNOLOGIA_IMAGE_USER}
ENTRYPOINT ["/acnologia"]
