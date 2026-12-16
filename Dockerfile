# One image, three roles: `runner-scaling guard`, `scaler` and `docker-policy`. Static binary on distroless, no shell.
FROM golang:1.27.5-alpine@sha256:5f45016684b61f62471a0fb44e9f5db16a4583df2cd2897c8e601123415c124d AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/runner-scaling ./cmd/runner-scaling
# Socket directories, group-writable for gid 65532, so a fresh named volume mounted there is usable without root.
RUN mkdir -p /out/run/runner-scaling /out/run/docker-policy

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/runner-scaling /usr/local/bin/runner-scaling
COPY --from=build --chown=65532:65532 --chmod=0775 /out/run /run
ENTRYPOINT ["/usr/local/bin/runner-scaling"]
