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
RUN mkdir -p /opt/duckdb-extensions && \
    /duckdb -c "SET extension_directory = '/opt/duckdb-extensions'; INSTALL postgres; INSTALL httpfs;"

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
    CGO_ENABLED=0 go build -trimpath -o /job-runner ./cmd/job-runner

FROM duckdb
COPY --from=duckdb-extensions /opt/duckdb-extensions /opt/duckdb-extensions
COPY --from=backend /controller /controller
COPY --from=backend /plugin-backend /plugin-backend
COPY --from=backend /runtime /runtime
COPY --from=backend /job-runner /job-runner
USER 65532:65532
ENTRYPOINT ["/controller"]
