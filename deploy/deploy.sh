#!/usr/bin/env bash
# Test, build a static Linux binary, upload it to Alwaysdata and restart the site.
#   deploy/deploy.sh
# Override the target with REMOTE=user@host REMOTE_DIR=folder.
set -euo pipefail
cd "$(dirname "$(readlink -f "$0")")/.."

REMOTE="${REMOTE:-prakhar@ssh-prakhar.alwaysdata.net}"
REMOTE_DIR="${REMOTE_DIR:-vending}"

echo "==> testing"
go vet ./...
go test ./...

echo "==> building"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o hub ./cmd/hub

echo "==> uploading to $REMOTE:$REMOTE_DIR"
ssh "$REMOTE" "mkdir -p '$REMOTE_DIR/data' '$REMOTE_DIR/backups' '$REMOTE_DIR/seed'"
scp -q hub "$REMOTE:$REMOTE_DIR/hub.new"
scp -q deploy/backup.sh "$REMOTE:$REMOTE_DIR/backup.sh"
scp -q deploy/ping-phone.sh "$REMOTE:$REMOTE_DIR/ping-phone.sh"
scp -q seed/vending.json "$REMOTE:$REMOTE_DIR/seed/vending.json"
if [ -f ~/.config/vending-machine/inbox-key ]; then
  # Opens the phone inbox (the dead drop only), at /portfolio/inbox.
  scp -q ~/.config/vending-machine/inbox-key "$REMOTE:$REMOTE_DIR/data/inbox-key"
  ssh "$REMOTE" "chmod 600 '$REMOTE_DIR/data/inbox-key'"
fi
if [ -f ~/.config/vending-machine/push-relay ]; then
  # The phone push goes through the relay in my Convex app (URL and secret, two lines).
  scp -q ~/.config/vending-machine/push-relay "$REMOTE:$REMOTE_DIR/data/push-relay"
  ssh "$REMOTE" "chmod 600 '$REMOTE_DIR/data/push-relay'"
fi
if [ -f ~/.config/vending-machine/ntfy-topic ]; then
  # The dead drop pings my phone through this private ntfy topic (length only, never text).
  scp -q ~/.config/vending-machine/ntfy-topic "$REMOTE:$REMOTE_DIR/data/ntfy-topic"
  ssh "$REMOTE" "chmod 600 '$REMOTE_DIR/data/ntfy-topic'"
fi
if [ -f ~/.config/vending-machine/ntfy-token ]; then
  # An ntfy access token, so pushes are limited per account, not per (shared) IP.
  scp -q ~/.config/vending-machine/ntfy-token "$REMOTE:$REMOTE_DIR/data/ntfy-token"
  ssh "$REMOTE" "chmod 600 '$REMOTE_DIR/data/ntfy-token'"
fi
if [ -f .admin-secret ]; then
  # Kept in a file, not the site's environment, which Alwaysdata copies into its site log.
  scp -q .admin-secret "$REMOTE:$REMOTE_DIR/data/admin-secret"
  ssh "$REMOTE" "chmod 600 '$REMOTE_DIR/data/admin-secret'"
fi

echo "==> installing and seeding"
# mv swaps the binary atomically. SSH cannot see the site's process, so the running hub
# notices the new file itself after its next request, exits cleanly, and Alwaysdata starts
# the new binary on the request after that.
ssh "$REMOTE" "cd '$REMOTE_DIR' && mv hub.new hub && chmod +x hub backup.sh ping-phone.sh \
  && DATA_DIR=data ./hub seed seed/vending.json"

echo "==> nudging the running hub to restart (about 20 s)"
# It checks for a new binary at most every 15 s, after serving a request.
for _ in 1 2; do curl -s -o /dev/null https://prakhar.alwaysdata.net/healthz || true; sleep 16; done
curl -s -o /dev/null https://prakhar.alwaysdata.net/healthz || true

echo "==> done. Check: curl -s https://prakhar.alwaysdata.net/healthz"
