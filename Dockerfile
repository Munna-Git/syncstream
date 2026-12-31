# Stage 1: build a static binary.
FROM golang:1.24-alpine AS build
WORKDIR /src
# Copy only the module files first: Docker caches this layer, so dependencies
# are downloaded again only when go.mod or go.sum change.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/syncstream ./cmd/server

# Stage 2: a tiny image with just the binary. No shell and no package manager,
# so there is very little to attack. Runs as a non-root user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/syncstream /syncstream
EXPOSE 8080
ENTRYPOINT ["/syncstream"]
