// Package fleetapi is the fleet contract the hub's MCP and REST surfaces share with
// their clients: the request, result and view types of the fleet tools (dispatch,
// fleet status, backlog, manage_work, control, inspect, set_policy and the rest), the
// backend interfaces a fleet tool server is built on, the tool table and MCP server
// constructors (NewMCPServer and its variants), and RemoteFleetClient, which
// implements the backends over the hub's REST API for the CLI and `syre mcp`.
//
// The hub's FleetService (internal/controller) implements the backends in process.
// The package holds no state and imports neither the controller nor the daemon.
package fleetapi
