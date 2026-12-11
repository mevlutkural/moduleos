FROM golang:1.26.12-trixie@sha256:d4ca7b1da911392371dfaa6475e733b7a6426da36ab8d28ccc7b0899c8191cf9 AS builder
WORKDIR /fixture
COPY main.go ./
ARG VARIANT=a
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.variant=${VARIANT}" -o /fixture/server main.go
FROM gcr.io/distroless/static-debian13@sha256:15f8637509792e05b97d83451b0b6ccfa4abd548f997e406ac1e72c87fe1fa78
COPY --from=builder /fixture/server /server
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/server"]
