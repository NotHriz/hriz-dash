# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/hriz-dash ./cmd/hriz-dash

FROM scratch
ENV GOMEMLIMIT=24MiB
COPY --from=builder /out/hriz-dash /hriz-dash

EXPOSE 8080
ENTRYPOINT ["/hriz-dash"]
