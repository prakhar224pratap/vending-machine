#!/usr/bin/env bash
# Weekly on Alwaysdata (a Scheduled task): one test push down the same path a dead-drop
# notification takes (Alwaysdata -> the relay on Convex -> ntfy -> the phone). If any hop
# is broken it exits non-zero and Alwaysdata mails the error.
set -euo pipefail
cd "$(dirname "$(readlink -f "$0")")"
DATA_DIR=data ./hub ping-phone
