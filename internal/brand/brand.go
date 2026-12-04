// Package brand defines every externally visible name runbox uses (binary,
// env prefix, metric namespace, labels, unit and path names) and the names
// it used as gha-scaleset (until 0.23.0), which 1.x still accepts (rfc
// RBX-001). Nothing else spells them; a test guards that.
package brand

const (
	// Name is the project and binary name.
	Name = "runbox"
	// LegacyName is the binary name up to 0.23.0 (a symlink in 1.x).
	LegacyName = "gha-scaleset"

	// EnvPrefix prefixes every config env variable (RUNBOX_APP_CLIENTID).
	EnvPrefix = "RUNBOX_"
	// LegacyEnvPrefix is read with a deprecation warning in 1.x.
	LegacyEnvPrefix = "GHA_SCALESET_"

	// MetricsNamespace prefixes every metric (runbox_runners).
	MetricsNamespace = "runbox"
	// LegacyMetricsNamespace: every family is also served under it while
	// metrics.legacyNames is on.
	LegacyMetricsNamespace = "gha_scaleset"

	// LabelPrefix prefixes container, image and network labels.
	LabelPrefix = "io.github.bigbadbyte.runbox."
	// LegacyLabelPrefix: written next to LabelPrefix and read as a fallback,
	// so a daemon adopts runners started by 0.2x and a 0.2x daemon (after a
	// rollback) adopts runners started by 1.x.
	LegacyLabelPrefix = "io.bbb.gha-scaleset."
)

// Label returns the label key for k (e.g. "managed").
func Label(k string) string { return LabelPrefix + k }

// LegacyLabel returns the 0.2x label key for k.
func LegacyLabel(k string) string { return LegacyLabelPrefix + k }

// Metric returns the full metric name for a name without namespace.
func Metric(name string) string { return MetricsNamespace + "_" + name }

// Service users and systemd units (deploy/*.service, install scripts).
const (
	// DaemonUser is the unprivileged user the daemon drops to (config user:).
	DaemonUser = "runbox"
	// DNSUser owns the DNS forwarder (runbox-dns.service).
	DNSUser = "runbox-dns"
	// RegistryCacheUser owns the registry cache and its data.
	RegistryCacheUser = "runbox-registry-cache"
	// Unit is the daemon's systemd unit.
	Unit = "runbox.service"
	// DNSUnit, RegistryCacheUnit, RegistryCacheStorageUnit: the side services.
	DNSUnit                  = "runbox-dns.service"
	RegistryCacheUnit        = "runbox-registry-cache.service"
	RegistryCacheStorageUnit = "runbox-registry-cache-storage.service"
)
