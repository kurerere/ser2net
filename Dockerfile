FROM golang:1.27-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ser2net ./cmd/ser2net

FROM scratch
COPY --from=build /out/ser2net /ser2net
EXPOSE 2000 8080
ENTRYPOINT ["/ser2net"]
CMD ["-device", "/dev/ttyUSB0", "-listen", ":2000", "-web", ":8080"]
