FROM golang:1.26.12-alpine as builder
RUN apk add --no-cache tzdata ca-certificates
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN GOOS=linux CGO_ENABLED=0 go build -o gopay ./cmd

FROM scratch
WORKDIR /app
COPY --from=builder /app/ /app/
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo
# scratch has no root certificates; without them every TLS-verifying provider call fails.
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
ENV TZ=Europe/Istanbul
ENTRYPOINT [ "/app/gopay"]