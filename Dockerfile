FROM node:24-bookworm-slim AS frontend
WORKDIR /src
COPY package.json package-lock.json* ./
RUN if [ -f package-lock.json ]; then npm ci; else npm install; fi
COPY tsconfig.json vite.config.ts ./
COPY src ./src
RUN npm run build

FROM golang:1.27 AS backend
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY api ./api
COPY cmd ./cmd
COPY internal ./internal
COPY --from=frontend /src/cmd/plugin-backend/dist/main.js ./cmd/plugin-backend/dist/main.js
RUN CGO_ENABLED=0 go build -trimpath -o /controller ./cmd/controller && \
    CGO_ENABLED=0 go build -trimpath -o /plugin-backend ./cmd/plugin-backend

FROM gcr.io/distroless/static:nonroot
COPY --from=backend /controller /controller
COPY --from=backend /plugin-backend /plugin-backend
USER 65532:65532
ENTRYPOINT ["/controller"]
