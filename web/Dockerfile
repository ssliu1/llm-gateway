# Stage 1: build the static console with Node. Stage 2: serve it with nginx.
# The built files are the same for every CPU, so they are built once, on the build machine.
FROM --platform=$BUILDPLATFORM node:22-alpine AS build
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY . .
RUN npm run build

# The unprivileged variant of the official image: runs as uid 101 and keeps its pid and temporary files in /tmp.
# A non-root process cannot count on binding port 80, so it listens on 8080.
FROM nginxinc/nginx-unprivileged:1.27-alpine
COPY nginx.conf /etc/nginx/conf.d/default.conf
COPY --from=build /app/dist /usr/share/nginx/html
EXPOSE 8080
