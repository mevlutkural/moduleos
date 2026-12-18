package genesis

import (
	"encoding/json"
	"errors"
	"strings"
)

// Exact public config inventory (config.go environmentKeys), not arbitrary
// container/host environment. Credentials are never hashed into public proof.
var configurationKeys = strings.Fields(`ENV LOG_LEVEL LISTEN_ADDRESS PORT DOCKER_ENDPOINT DOCKER_SOCKET BASE_DOMAIN DATABASE_PATH API_KEY API_KEY_FILE INGRESS_NETWORK CORS_ALLOWED_ORIGINS ALLOWED_MOUNT_ROOTS RECONCILE_INTERVAL RECONCILE_MAX_BACKOFF RECONCILE_WORKERS DEPLOYMENT_TIMEOUT STABILIZATION_WINDOW SHUTDOWN_TIMEOUT READINESS_TIMEOUT HTTP_READ_TIMEOUT HTTP_WRITE_TIMEOUT HTTP_IDLE_TIMEOUT HTTP_BODY_LIMIT MAX_REPLICAS MAX_APPLICATIONS MAX_PROJECTS MAX_LOG_TAIL MAX_LOG_PAYLOAD_BYTES MAX_SSE_CONNECTIONS MAX_SSE_CONNECTIONS_PER_APP LOG_TAIL_TIMEOUT SSE_OPEN_TIMEOUT SSE_HEARTBEAT_INTERVAL SSE_IDLE_TIMEOUT SSE_MAX_DURATION SSE_INITIAL_TAIL REQUEST_CONCURRENCY`)

func configurationProof(env []string) (string, error) {
	known := map[string]bool{}
	for _, k := range configurationKeys {
		known[k] = true
		known["MODULEOS_"+k] = true
	}
	values := map[string]string{}
	seen := map[string]bool{}
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || !known[k] {
			continue
		}
		if seen[k] {
			return "", errors.New("configuration_invalid")
		}
		seen[k] = true
		if strings.TrimPrefix(k, "MODULEOS_") == "API_KEY" {
			if v != "" {
				return "", errors.New("configuration_credential_refused")
			}
			continue
		}
		values[k] = v
	}
	data, _ := json.Marshal(values)
	return hashLab(data), nil
}
