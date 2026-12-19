FROM golang:1.27-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ser2net ./cmd/ser2net

FROM alpine:3.22
COPY --from=build /out/ser2net /ser2net
EXPOSE 2000 2001
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 CMD wget -qO- http://127.0.0.1:2001/api/status >/dev/null || exit 1
ENTRYPOINT ["/ser2net"]
CMD ["-device", "/dev/ttyUSB0", "-listen", ":2000", "-web", ":2001"]
