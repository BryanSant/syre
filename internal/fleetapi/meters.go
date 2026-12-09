package fleetapi

import ()

// MeterState is how much of a meter is known.
type MeterState string

const (
	// MeterOK: usage and the agents' share of it are known.
	MeterOK MeterState = "ok"
	// MeterUnsplit: usage is known, the agents' share is not reported yet (no process
	// sample yet; for disk, no walk of Syre's files yet). Other holds all of the usage.
	MeterUnsplit MeterState = "unsplit"
	// MeterNoData: nothing is known yet (no heartbeat, or the platform reports nothing).
	MeterNoData MeterState = "no_data"
)

// MeterUnit is the unit of a meter's amounts.
type MeterUnit string

const (
	// MeterThreads: CPU hardware threads (cores as the OS counts them).
	MeterThreads MeterUnit = "threads"
	// MeterMB: megabytes (memory, disk).
	MeterMB MeterUnit = "mb"
)

// MeterRule is the admission rule that sets a meter's limit.
type MeterRule string

const (
	// RuleHoldBand: the load hold band (HoldLoadThreshold) on this resource's component.
	RuleHoldBand MeterRule = "hold_band"
	// RuleLaunchReserve: RAM headroom must cover the next launch's reserve.
	RuleLaunchReserve MeterRule = "launch_reserve"
	// RuleMaxLoadAvg: the machine policy's max_loadavg (compares the load average).
	RuleMaxLoadAvg MeterRule = "max_loadavg"
	// RuleReserveCPU: the machine policy's reserve_cpu (compares the load average).
	RuleReserveCPU MeterRule = "reserve_cpu"
	// RuleFreeRAM: the survival reserve plus the policy's min free and reserved RAM.
	RuleFreeRAM MeterRule = "min_free_ram"
	// RuleDiskReserve: the disk survival reserve (capacity.DiskSurvivalReserveGB).
	RuleDiskReserve MeterRule = "disk_reserve"
)

// ResourceMeter is one resource's meter. Agents + Other is the usage; the free part is
// what is left of Total after the usage and HeldBack.
type ResourceMeter struct {
	State MeterState `json:"state"`
	Unit  MeterUnit  `json:"unit"`
	Total float64    `json:"total"`
	// Agents is what Syre's agents (their sessions, syred and its helpers; for disk,
	// Syre's own files) use; Other everything else.
	Agents float64 `json:"agents"`
	Other  float64 `json:"other"`
	// AgentsPartial: Agents is a lower bound (the disk walk ran out of its budget).
	AgentsPartial bool `json:"agents_partial,omitzero"`
	// HeldBack is what admission keeps for the user and the OS (reserves, the Syre
	// Share), drawn at the right end of the meter.
	HeldBack float64 `json:"held_back"`
	// Limit is the usage at which new automatic work waits (nil: no rule limits this
	// resource), set by Rule. For a rule on the load average it is the usage plus the
	// room that rule leaves, so Limit − usage is always the room.
	Limit *float64  `json:"limit,omitzero"`
	Rule  MeterRule `json:"rule,omitempty"`
	// Room is how much more usage new work has before it waits (no limit: what is free).
	Room float64 `json:"room"`
	// Full: usage is past a rule's line, so that rule holds new automatic work (the hold
	// band weighs the smoothed load score, so it closes and reopens a few seconds after
	// the component crosses its line).
	Full bool `json:"full,omitzero"`
}

// MachineMeters are a machine's three meters.
type MachineMeters struct {
	CPU    ResourceMeter `json:"cpu"`
	Memory ResourceMeter `json:"memory"`
	Disk   ResourceMeter `json:"disk"`
}
