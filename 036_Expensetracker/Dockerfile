FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/api ./cmd/api
RUN mkdir /data

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/api /api
COPY --from=build --chown=nonroot:nonroot /data /data
ENV DB_PATH=/data/expenses.db
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/api"]
