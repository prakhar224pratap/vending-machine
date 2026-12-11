#!/usr/bin/env bash
# Moderate from the laptop.
#   deploy/admin.sh flagged          list flagged and pending slips
#   deploy/admin.sh restore <id>     put a slip back (also approves pending ones)
#   deploy/admin.sh hide <id>        take a slip out for good
# The admin secret is read from $ADMIN_SECRET, the git-ignored .admin-secret file,
# or the backup copy in ~/.config/vending-machine/admin-secret.
set -euo pipefail
cd "$(dirname "$(readlink -f "$0")")/.."
API="${API:-https://prakhar.alwaysdata.net}/vending/admin"
SECRET="${ADMIN_SECRET:-$(cat .admin-secret 2>/dev/null || cat ~/.config/vending-machine/admin-secret 2>/dev/null || true)}"
[[ -n "$SECRET" ]] || { echo "Set ADMIN_SECRET or create .admin-secret" >&2; exit 1; }
auth=(-H "Authorization: Bearer $SECRET")

case "${1:-}" in
  flagged) curl -fsS "${auth[@]}" "$API/flagged" | python3 -m json.tool ;;
  restore|hide)
    [[ "${2:-}" =~ ^[0-9]+$ ]] || { echo "usage: $0 $1 <id>" >&2; exit 2; }
    curl -fsS -X POST "${auth[@]}" "$API/$1/$2"; echo ;;
  *) sed -n '2,6p' "$0"; exit 2 ;;
esac
