FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN mkdir /data && chown 65532:65532 /data
FROM build AS build-recorder
RUN CGO_ENABLED=0 go build -o /recorder ./cmd/recorder
FROM build AS build-eventlogger
RUN CGO_ENABLED=0 go build -o /eventlogger ./cmd/eventlogger
FROM build AS build-pbx
RUN CGO_ENABLED=0 go build -o /pbx .
FROM scratch AS base
COPY --from=build --chown=65532:65532 /data /data
USER 65532:65532
FROM base AS recorder
COPY --from=build-recorder /recorder /recorder
ENTRYPOINT ["/recorder"]
FROM base AS eventlogger
COPY --from=build-eventlogger /eventlogger /eventlogger
ENTRYPOINT ["/eventlogger"]
FROM base AS pbx
COPY --from=build-pbx /pbx /pbx
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
ENTRYPOINT ["/pbx"]
