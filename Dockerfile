# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mockway ./cmd/mockway

FROM gcr.io/distroless/static-debian12
COPY --from=builder /out/mockway /usr/local/bin/mockway
ENTRYPOINT ["/usr/local/bin/mockway"]
CMD ["serve"]
