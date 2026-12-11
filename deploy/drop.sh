#!/usr/bin/env bash
# Read and answer the portfolio's dead drop from the laptop.
#   deploy/drop.sh                 list messages (state and length only)
#   deploy/drop.sh read <id>       show one message; its text is deleted 10 minutes later
#   deploy/drop.sh keep <id>       keep a read message's text for 24 h (from the first read) to answer later
#   deploy/drop.sh reply <id> "…"  leave a reply; the sender collects it once with their ticket
#   deploy/drop.sh pair            send my phone a one-time link that unlocks the phone inbox
# The admin secret is read the same way as deploy/admin.sh.
set -euo pipefail
cd "$(dirname "$(readlink -f "$0")")/.."
API="${API:-https://prakhar.alwaysdata.net}/portfolio/admin/drops"
SECRET="${ADMIN_SECRET:-$(cat .admin-secret 2>/dev/null || cat ~/.config/vending-machine/admin-secret 2>/dev/null || true)}"
[[ -n "$SECRET" ]] || { echo "Set ADMIN_SECRET or create .admin-secret" >&2; exit 1; }
auth=(-H "Authorization: Bearer $SECRET")
id_ok() { [[ "${1:-}" =~ ^[0-9]+$ ]] || { echo "usage: $0 $2 <id>" >&2; exit 2; }; }

LIST_PY=$(cat <<'PY'
import json, sys, time
drops = json.load(sys.stdin)["drops"]
if not drops:
    print("the drop is empty")
for d in drops:
    ago = int(time.time()) - d["created_at"]
    when = f"{ago // 86400} d ago" if ago >= 86400 else f"{ago // 3600} h ago" if ago >= 3600 else f"{ago // 60} min ago"
    size = f", {d['chars']} characters" if d.get("chars") else ""
    print(f"#{d['id']:<4} {d['state']:<10} {when}{size}")
PY
)
READ_PY=$(cat <<'PY'
import json, sys
d = json.load(sys.stdin)
print(d["message"])
m = d['deleted_in_s'] // 60
print(f"\n(deleted from the server in {m // 60} h {m % 60} min)" if m >= 60 else f"\n(deleted from the server in {m} min. to answer later: drop.sh keep {d['id']})")
PY
)
PAIR_PY=$(cat <<'PY'
import json, sys
d = json.load(sys.stdin)
if d.get("pushed"):
    print("sent to your phone. tap the notification within 10 minutes; the link works once.")
else:
    print("no phone push is set up. open this on the phone within 10 minutes:")
    print(d["link"])
PY
)

case "${1:-list}" in
  list) curl -fsS "${auth[@]}" "$API" | python3 -c "$LIST_PY" ;;
  read)
    id_ok "${2:-}" read
    curl -fsS -X POST "${auth[@]}" "$API/$2/read" | python3 -c "$READ_PY" ;;
  reply)
    id_ok "${2:-}" reply
    [[ -n "${3:-}" ]] || { echo "usage: $0 reply <id> \"your reply\"" >&2; exit 2; }
    body=$(python3 -c 'import json, sys; print(json.dumps({"reply": sys.argv[1]}))' "$3")
    curl -fsS -X POST "${auth[@]}" -H "Content-Type: application/json" -d "$body" "$API/$2/reply"; echo ;;
  pair)
    curl -fsS -X POST "${auth[@]}" "${API%/drops}/pair" | python3 -c "$PAIR_PY" ;;
  keep)
    id_ok "${2:-}" keep
    curl -fsS -X POST "${auth[@]}" "$API/$2/keep" | python3 -c 'import json,sys,time; d=json.load(sys.stdin); print("kept until", time.strftime("%a %H:%M", time.localtime(d["kept_until"])), "then deleted")' ;;
  *) sed -n '2,8p' "$0"; exit 2 ;;
esac
