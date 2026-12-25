FROM golang:1.27 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
COPY main.go .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o /demo-app main.go

FROM gcr.io/distroless/static:nonroot
ARG APP_VERSION=v1
ARG ERROR_RATE=0.0
ENV APP_VERSION=${APP_VERSION}
ENV ERROR_RATE=${ERROR_RATE}
ENV PORT=8080

COPY --from=builder /demo-app /demo-app
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/demo-app"]
