#!/usr/bin/env bash
# Daily backup on Alwaysdata (a Scheduled task): a consistent copy of the live database,
# keeping 30 days. Safe while the site is running (WAL mode + VACUUM INTO).
set -euo pipefail
cd "$(dirname "$(readlink -f "$0")")"
DATA_DIR=data ./hub sweep # the dead drop deletes what fell due while the site slept
DATA_DIR=data ./hub backup backups
find backups -name 'vending-*.db' -mtime +30 -delete
