# syntax=docker/dockerfile:1
# Server image shared by every role and environment (design.md §12.4).
# The role is the first argument: api | notify | worker <job> | migrate <cmd>.

FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/server ./cmd/server && \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/admin ./cmd/admin

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/server /server
# Operators run it with `kubectl exec` / `docker compose exec` (design.md §13.4).
COPY --from=build /out/admin /admin
USER nonroot:nonroot
ENTRYPOINT ["/server"]
