# Multi-stage Dockerfile for the SvelteKit UI (adapter-node).
# Build context: modules/ui
#
# Base image pinned to minor version. Override with a digest-pinned
# reference for production builds where supply-chain integrity matters:
#   docker build --build-arg NODE_IMAGE=node:20-alpine@sha256:... ...
ARG NODE_IMAGE=node:20-alpine
FROM ${NODE_IMAGE} AS builder
WORKDIR /src
COPY package.json package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY . .
ARG VITE_MOCK_AUTH=0
ARG VITE_USE_MOCK=0
ENV VITE_MOCK_AUTH=${VITE_MOCK_AUTH} \
    VITE_USE_MOCK=${VITE_USE_MOCK}
RUN npm run build:prod

FROM ${NODE_IMAGE} AS runtime
WORKDIR /app
ENV NODE_ENV=production \
    PORT=3000 \
    HOST=0.0.0.0
COPY --from=builder /src/build ./build
COPY --from=builder /src/package.json /src/package-lock.json ./
RUN npm ci --omit=dev --no-audit --no-fund && npm cache clean --force
EXPOSE 3000
USER node
CMD ["node", "build"]
