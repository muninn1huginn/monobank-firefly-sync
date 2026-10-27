#!/bin/sh
# Local run: reads variables from scripts/.env.sec (git-ignored) and starts ./app
set -eu
set -a
. ./scripts/.env.sec
set +a
exec ./app
