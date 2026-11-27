#!/bin/sh
# Starts a throwaway Synapse for the Matrix driver's tests and prints the
# environment they need:
#
#   eval "$(hack/matrix-synapse.sh)"
#   go test -tags goolm ./drivers/matrix/
#
# Stop it with: docker rm -f phei-synapse
set -eu
name=${PHEI_SYNAPSE_NAME:-phei-synapse}
port=${PHEI_SYNAPSE_PORT:-18008}
image=${PHEI_SYNAPSE_IMAGE:-matrixdotorg/synapse:latest}
secret=phei-test-secret

docker rm -f "$name" >/dev/null 2>&1 || true
docker volume rm "$name" >/dev/null 2>&1 || true
docker volume create "$name" >/dev/null
docker run --rm -v "$name:/data" -e SYNAPSE_SERVER_NAME=phei.test -e SYNAPSE_REPORT_STATS=no "$image" generate >/dev/null
# Tests register users with the shared secret and must not be rate-limited.
docker run --rm -i -v "$name:/data" --entrypoint sh "$image" -c "sed -i '/^registration_shared_secret:/d' /data/homeserver.yaml && echo >> /data/homeserver.yaml && cat >> /data/homeserver.yaml" <<EOF
registration_shared_secret: "$secret"
rc_message: {per_second: 1000, burst_count: 1000}
rc_registration: {per_second: 1000, burst_count: 1000}
rc_login:
  address: {per_second: 1000, burst_count: 1000}
  account: {per_second: 1000, burst_count: 1000}
  failed_attempts: {per_second: 1000, burst_count: 1000}
rc_joins:
  local: {per_second: 1000, burst_count: 1000}
  remote: {per_second: 1000, burst_count: 1000}
rc_invites:
  per_room: {per_second: 1000, burst_count: 1000}
  per_user: {per_second: 1000, burst_count: 1000}
  per_issuer: {per_second: 1000, burst_count: 1000}
rc_key_requests: {per_second: 1000, burst_count: 1000}
rc_room_creation: {per_second: 1000, burst_count: 1000}
EOF
docker run -d --name "$name" -v "$name:/data" -p "127.0.0.1:$port:8008" "$image" >/dev/null

i=0
until curl -fsS "http://127.0.0.1:$port/health" >/dev/null 2>&1; do
	i=$((i + 1))
	if [ "$i" -gt 60 ]; then
		echo "synapse did not come up:" >&2
		docker logs "$name" 2>&1 | tail -20 >&2
		exit 1
	fi
	sleep 1
done
echo "export PHEI_MATRIX_HOMESERVER=http://127.0.0.1:$port"
echo "export PHEI_MATRIX_REGISTRATION_SECRET=$secret"
