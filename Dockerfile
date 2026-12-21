# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.26.12-bookworm@sha256:d82c8c8dab5c865232fec0667bc1d1e7796800739ec1cac0c9ba88dd744adeb0 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /out/pairwithme ./cmd/pairwithme

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/pairwithme /pairwithme
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/pairwithme"]
CMD ["webhook"]
