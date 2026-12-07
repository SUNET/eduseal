#!/usr/bin/env bash

set -e

. /opt/sunet/import_dev_pki_into_hsm.sh

echo ""
echo "$0: Starting eduseal_sealer"

exec /opt/sunet/eduseal_sealer
