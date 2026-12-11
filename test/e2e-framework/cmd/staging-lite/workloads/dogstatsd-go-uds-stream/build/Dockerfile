FROM public.ecr.aws/docker/library/golang:1.26 AS build
WORKDIR /src
# .go.txt: the files are embedded in the staging-lite binary, whose module mustn't compile them.
COPY go.mod.txt go.mod
COPY main.go.txt main.go
RUN go mod tidy && CGO_ENABLED=0 go build -o /emitter .

FROM public.ecr.aws/docker/library/busybox:1.36
COPY --from=build /emitter /emitter
ENTRYPOINT ["/emitter"]
