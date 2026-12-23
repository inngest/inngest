package testutil

// Container image versions for testing
const (
	// ValkeyDefaultImage is the default Valkey image version for tests
	ValkeyDefaultImage = "valkey/valkey:9.2.2"

	// ValkeyDefaultImageAlpine is the default Valkey image version for tests
	ValkeyDefaultImageAlpine = "docker.io/valkey/valkey:9.2.2-alpine"

	// ValkeyV9Image is the Valkey 9 image version for tests
	ValkeyV9Image = "valkey/valkey:9.2.2"

	// ValkeyV8Image is the Valkey 8 image version for tests
	ValkeyV8Image = "valkey/valkey:8.0.1"

	// PostgresDefaultImage is the default PostgreSQL image version for tests
	PostgresDefaultImage = "postgres:17"
)

// ValkeyImages lists the Valkey versions that tests against a real server run on.
var ValkeyImages = []string{ValkeyV8Image, ValkeyDefaultImage}
