FROM node:24-bookworm-slim AS frontend
WORKDIR /src
COPY package.json package-lock.json* ./
RUN if [ -f package-lock.json ]; then npm ci; else npm install; fi
COPY tsconfig.json vite.config.ts ./
COPY src ./src
RUN npm run build

FROM duckdb/duckdb@sha256:6f42e04517e2445b525d105dcfd12ef774c30d29f7e124c72daaf655fcffc0bb AS duckdb

FROM frontend AS duckdb-extensions
COPY --from=duckdb /duckdb /duckdb
RUN /duckdb -c "INSTALL postgres; INSTALL httpfs; INSTALL ducklake;" && \
    extension_root="$(find / -type d -path '*/.duckdb/extensions' -print -quit)" && \
    test -n "$extension_root" && \
    mkdir /duckdb-extensions && \
    cp -a "$extension_root/." /duckdb-extensions/ && \
    test -n "$(find /duckdb-extensions -type f -print -quit)"

FROM golang:1.27 AS backend
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY api ./api
COPY cmd ./cmd
COPY internal ./internal
COPY --from=frontend /src/cmd/plugin-backend/dist/main.js ./cmd/plugin-backend/dist/main.js
RUN CGO_ENABLED=0 go build -trimpath -o /controller ./cmd/controller && \
    CGO_ENABLED=0 go build -trimpath -o /plugin-backend ./cmd/plugin-backend && \
    CGO_ENABLED=0 go build -trimpath -o /runtime ./cmd/runtime && \
    CGO_ENABLED=0 go build -trimpath -o /job-runner ./cmd/job-runner && \
    CGO_ENABLED=0 go build -trimpath -o /duckdb-launcher ./cmd/duckdb-launcher && \
    CGO_ENABLED=0 go build -trimpath -o /activation-gateway ./cmd/activation-gateway

FROM duckdb
COPY --from=duckdb-extensions /duckdb-extensions /home/nonroot/.duckdb/extensions
COPY --from=backend /controller /controller
COPY --from=backend /plugin-backend /plugin-backend
COPY --from=backend /runtime /runtime
COPY --from=backend /job-runner /job-runner
COPY --from=backend /duckdb-launcher /duckdb-launcher
COPY --from=backend /activation-gateway /activation-gateway
USER 65532:65532
ENTRYPOINT ["/controller"]
