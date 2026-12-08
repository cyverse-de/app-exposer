# Build from the repository root: substrate-operator's go.mod replaces the
# app-exposer module with ../, so the whole repository is the build context.
FROM golang:1.27 AS builder

WORKDIR /build

COPY go.mod go.sum ./
COPY substrate-operator/go.mod substrate-operator/go.sum substrate-operator/
RUN cd substrate-operator && go mod download

COPY . .

ENV CGO_ENABLED=0
RUN cd substrate-operator && go build -ldflags='-w -s' -o /substrate-operator .

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /substrate-operator /substrate-operator

EXPOSE 60001 60002

ENTRYPOINT ["/substrate-operator"]
