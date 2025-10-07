# Build and run the url2gfm service.  We base the image on
# golang:1.25-bookworm which includes Debian Bookworm with Go 1.25.
FROM golang:1.25-bookworm AS builder

# Install dependencies required by the Chromium binary that Rod
# downloads.  These packages are minimal but sufficient for headless
# operation.  See the Rod documentation for updated lists.
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    fonts-liberation \
    libasound2 \
    libatk1.0-0 \
    libatk-bridge2.0-0 \
    libc6 \
    libcairo2 \
    libcups2 \
    libdbus-1-3 \
    libdrm2 \
    libexpat1 \
    libfontconfig1 \
    libgbm1 \
    libglib2.0-0 \
    libgtk-3-0 \
    libnspr4 \
    libnss3 \
    libpango-1.0-0 \
    libx11-6 \
    libx11-xcb1 \
    libxau6 \
    libxcb1 \
    libxcomposite1 \
    libxdamage1 \
    libxext6 \
    libxfixes3 \
    libxrandr2 \
    libxrender1 \
    libxshmfence1 \
    libxtst6 \
    wget \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY url2gfm/go.mod ./
RUN go mod download

COPY url2gfm/ .

# Build the binary with CGO enabled so that Rod’s auto-downloaded
# Chromium can link against system libraries.  Disable CGO if you
# vendor a static Chromium.  We embed version information via -ldflags.
RUN CGO_ENABLED=1 go build -o url2gfm ./main.go

# Use a minimal runtime image.  We copy only the binary and rely on
# Debian’s base system for the Chromium libraries.  Set DISABLE_SANDBOX=1
# to allow headless Chrome to run in containers without a sandbox.
FROM debian:bookworm-slim AS runner
ENV PORT=8080 \
    DISABLE_SANDBOX=1

# Copy CA certificates and shared libraries required by Chromium.
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /usr/lib/x86_64-linux-gnu /usr/lib/x86_64-linux-gnu

WORKDIR /app
COPY --from=builder /app/url2gfm ./

EXPOSE 8080
CMD ["./url2gfm"]