package driver

// PinnedVersion is the ClickHouse GitHub release tag downloaded by
// EnsureBinary when no local clickhouse binary is present.
const PinnedVersion = "v26.10.4.207-stable"

// pinnedVersionNum is the numeric version segment embedded in Linux static
// tarball asset filenames.
const pinnedVersionNum = "26.10.4.207"

// pinnedChecksums maps release asset filenames to lowercase hex SHA-256
// digests. EnsureBinary always verifies the downloaded archive against its
// pinned digest and fails closed when a digest is missing or mismatched.
var pinnedChecksums = map[string]string{
	"clickhouse-macos-aarch64.zip":                                "7a72bc7849995c1f2e2590eda91ecb7318d53f58b51b76919769a9928421605f",
	"clickhouse-macos.zip":                                        "ba82e07b3fb12a6977db3f915ad1bc15a74410c3168f8fc9e7dc4757ca0fc357",
	"clickhouse-common-static-" + pinnedVersionNum + "-amd64.tgz": "e68aac912e830b2879cefea6f6efcd3eb745d87efd2b2644eab4fd5e54facfa0",
	"clickhouse-common-static-" + pinnedVersionNum + "-arm64.tgz": "37d020ca6324197e4282ef2e7cb877444bdce36a6d6fad1fd9087520c408eb91",
}
