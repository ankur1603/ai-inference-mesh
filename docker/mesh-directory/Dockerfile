FROM golang:1.26.12-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/mesh-directory ./cmd/mesh-directory
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -o /mesh-directory ./cmd/mesh-directory

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /mesh-directory /mesh-directory
ENTRYPOINT ["/mesh-directory"]
