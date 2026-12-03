# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/chewe ./cmd/chewe

FROM alpine:3.22
# ca-certificates: HTTPS to providers; git: installing skills and plugins;
# tzdata: schedules in the owner's timezone.
RUN apk add --no-cache ca-certificates git tzdata \
 && adduser -D -h /data -u 10001 chewe
COPY --from=build /out/chewe /usr/local/bin/chewe
COPY chewe.example.yaml /usr/local/share/chewe/chewe.example.yaml
USER chewe
WORKDIR /data
ENV HOME=/data
VOLUME /data
# Put chewe.yaml (and .env with the keys) in /data, with data_dir: /data.
ENTRYPOINT ["chewe", "-config", "/data/chewe.yaml"]
CMD ["serve"]
