FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /pbx . && CGO_ENABLED=0 go build -o /recorder ./cmd/recorder
RUN mkdir /data && chown 65532:65532 /data
FROM scratch
COPY --from=build /pbx /pbx
COPY --from=build /recorder /recorder
COPY --from=build --chown=65532:65532 /data /data
USER 65532:65532
ENTRYPOINT ["/pbx"]
