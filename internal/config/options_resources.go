package config

// resourcesOptions: per-runner min/max, host capacity and the runner slices (rfc GHA-009, GHA-011).
func resourcesOptions() []option {
	return concat(runnerMaxOptions(), runnerMinOptions(), hostOptions(), limitsOptions())
}

// runnerMaxOptions: per-runner limits (runner.resources.max).
func runnerMaxOptions() []option {
	return []option{
		mk("runner.resources.max.cpus", kNumber, "4", "CPU limit per runner (cores, fractional allowed; CFS quota). 0 = unlimited.",
			func() (func(*Config, string) error, func(*Config) string) {
				return float(func(c *Config) *float64 { return &c.Run.Resources.Max.CPUs })
			}).minimum(0).unlimitedCeiling(),
		mk("runner.resources.max.memoryMB", kInt, "10240", "Memory limit per runner in MiB (memory.max, no extra swap).",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Resources.Max.MemoryMB })
			}).minimum(512).ceiling(),
		mk("runner.resources.max.pids", kInt, "16384", "Max processes per runner container.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Resources.Max.Pids })
			}).minimum(0).unlimitedCeiling(),
		mk("runner.resources.max.diskMB", kInt, "0", "Hard cap on each runner's own disk (its writable layer and its /var/lib/docker): an ext4 image of exactly this size, created at runner start and removed with it. 0 = no cap (shares the host disk).",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Resources.Max.DiskMB })
			}).minimum(0).unlimitedCeiling(),
		mk("runner.resources.max.ioReadMBps", kInt, "0", "Per-runner read bandwidth limit in MB/s on the disk holding its data (cgroup io.max). 0 = unlimited.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Resources.Max.IOReadMBps })
			}).minimum(0).unlimitedCeiling(),
		mk("runner.resources.max.ioWriteMBps", kInt, "0", "Per-runner write bandwidth limit in MB/s (cgroup io.max). 0 = unlimited.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Resources.Max.IOWriteMBps })
			}).minimum(0).unlimitedCeiling(),
		mk("runner.resources.max.ioReadIOPS", kInt, "0", "Per-runner read operations per second limit (cgroup io.max riops). 0 = unlimited.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Resources.Max.IOReadIOPS })
			}).minimum(0).unlimitedCeiling(),
		mk("runner.resources.max.ioWriteIOPS", kInt, "0", "Per-runner write operations per second limit (cgroup io.max wiops). 0 = unlimited.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Resources.Max.IOWriteIOPS })
			}).minimum(0).unlimitedCeiling(),
	}
}

// runnerMinOptions: per-runner guarantees, waiting and priority (rfc GHA-011).
func runnerMinOptions() []option {
	return []option{
		mk("runner.resources.min.cpus", kNumber, "0", "Guaranteed CPUs per runner: booked against host.capacity - host.reserve before a runner starts (no room = the job stays queued at GitHub), and the runner's CPU share under contention (cpu.weight; also its io.weight). Idle CPU stays usable by anyone. 0 = no guarantee, not booked.",
			func() (func(*Config, string) error, func(*Config) string) {
				return float(func(c *Config) *float64 { return &c.Run.Resources.Min.CPUs })
			}).minimum(0),
		mk("runner.resources.min.memoryMB", kInt, "0", "Guaranteed memory per runner in MiB: booked like min.cpus (plus a check of MemAvailable) and protected from reclaim (memory.low; runners then run in runbox-runners.slice). <= max.memoryMB. 0 = no guarantee.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Resources.Min.MemoryMB })
			}).minimum(0),
		mk("runner.resources.advertise", kString, "max", "What this scale set tells GitHub it can take on every poll (rfc GHA-041). max: maxRunners, always (GitHub keeps assigning jobs to a full host; they wait for room here). admittable: the runners it has plus how many more of its min fit on the host now (as admission decides, waiting profiles' room excluded), so a full host stops being given jobs and GitHub sends them to other scale sets with the same labels. Needs a min; without one it is the same as max.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.Resources.Advertise })
			}).choices("max", "admittable"),
		mk("runner.resources.min.diskMB", kInt, "0", "Guaranteed disk per runner in MiB, booked against the host's free disk. Needs max.diskMB (the cap) >= it. 0 = no guarantee.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Resources.Min.DiskMB })
			}).minimum(0),
		mk("runner.priority", kInt, "0", "When several profiles wait for room, higher priority gets it first (ties: first come first served). While one waits, other profiles only start runners that leave it its room.",
			func() (func(*Config, string) error, func(*Config) string) {
				return integer(func(c *Config) *int { return &c.Run.Priority })
			}),
	}
}

// hostOptions: what the server has for runner mins (root only).
func hostOptions() []option {
	return []option{
		mk("host.capacity.cpus", kNumber, "0", "CPUs the server has for runner mins (cores). 0 = detected (online CPUs).",
			func() (func(*Config, string) error, func(*Config) string) {
				return float(func(c *Config) *float64 { return &c.Host.Capacity.CPUs })
			}).minimum(0).root(),
		mk("host.capacity.memoryMB", kInt, "0", "Memory the server has in MiB. 0 = detected (MemTotal).",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Host.Capacity.MemoryMB })
			}).minimum(0).root(),
		mk("host.capacity.diskMB", kInt, "0", "Disk in MiB for runner disks. 0 = detected (free space of the runner disk's filesystem at start).",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Host.Capacity.DiskMB })
			}).minimum(0).root(),
		mk("host.reserve.cpus", kNumber, "0", "CPUs never booked for runners (OS, other services on the host).",
			func() (func(*Config, string) error, func(*Config) string) {
				return float(func(c *Config) *float64 { return &c.Host.Reserve.CPUs })
			}).minimum(0).root(),
		mk("host.reserve.memoryMB", kInt, "0", "Memory in MiB never booked for runners.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Host.Reserve.MemoryMB })
			}).minimum(0).root(),
		mk("host.reserve.diskMB", kInt, "0", "Disk in MiB never booked for runners.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Host.Reserve.DiskMB })
			}).minimum(0).root(),
	}
}

// limitsOptions: all runners together (systemd slices).
func limitsOptions() []option {
	return []option{
		mk("limits.cpus", kNumber, "0", "Total CPUs all runners may use together (root: server-wide slice runbox-runners.slice; profile: its own sub-slice, may only lower the root's). 0 = no cap.",
			func() (func(*Config, string) error, func(*Config) string) {
				return float(func(c *Config) *float64 { return &c.Limits.CPUs })
			}).minimum(0).unlimitedCeiling(),
		mk("limits.memoryMB", kInt, "0", "Total memory in MB all runners may use together (root: server-wide; profile: its own, may only lower). 0 = no cap.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Limits.MemoryMB })
			}).minimum(0).unlimitedCeiling(),
	}
}
