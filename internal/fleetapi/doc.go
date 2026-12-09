// Package fleetapi is the fleet contract the hub's MCP and REST surfaces share with
// their clients: the request, result and view types of the fleet tools (dispatch,
// fleet status, backlog, manage_work, control, inspect, set_policy and the rest) and
// the backend interfaces a fleet tool server is built on.
//
// The hub's FleetService (internal/controller) implements the backends; the CLI and
// `syre mcp` reach a hub through the same types. The package holds no state and
// imports neither the controller nor the daemon.
package fleetapi
