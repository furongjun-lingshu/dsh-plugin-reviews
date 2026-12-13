FROM golang:1.27.5 AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/review/ ./cmd/review/
COPY internal/ ./internal/
COPY migrations/ ./migrations/
RUN go build -mod=readonly -trimpath -o /out/review ./cmd/review

# Go embeds migrations, templates, static assets and tzdata. Keep trusted roots for GitHub.
FROM alpine:3
WORKDIR /app
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/review /usr/local/bin/review
USER 10001:10001
EXPOSE 3100
ENTRYPOINT ["/usr/local/bin/review"]
CMD ["serve"]
