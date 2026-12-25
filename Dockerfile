FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY web ./web
RUN CGO_ENABLED=0 go build -o /out/toklens .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=build /out/toklens /usr/local/bin/toklens
EXPOSE 8080
CMD ["toklens"]
