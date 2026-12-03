# Build from the repository root, since substrate-operator's module replaces
# the root module with ../:
#   docker build -f substrate-operator/cmd/vice-transfers/Dockerfile .
FROM golang:1.27 AS builder

WORKDIR /build
COPY go.mod go.sum ./
COPY substrate-operator/go.mod substrate-operator/go.sum substrate-operator/
RUN go mod download && cd substrate-operator && go mod download

COPY . .
ENV CGO_ENABLED=0
# Matches the Justfile's vice-transfers recipe; .dockerignore leaves the
# Justfile out of the build context.
RUN cd substrate-operator && go build -ldflags='-w -s' -o ../bin/vice-transfers ./cmd/vice-transfers

# Root, so it can give the files it downloads to the app's user.
FROM gcr.io/distroless/static-debian12

COPY --from=builder /build/bin/vice-transfers /vice-transfers

EXPOSE 60001

ENTRYPOINT ["/vice-transfers"]
