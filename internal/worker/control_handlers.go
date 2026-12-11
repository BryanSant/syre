package worker

// The daemon's own hub messages, registered with d.handlers the way the factory
// domains register theirs (daemon_modules.go). Each family lives in its own
// control_<family>.go file; handleControlMessage routes to them through
// d.handlers.Dispatch after the chains that still match by hand (MCP replies, chats,
// sign-ins, transfers, updates and guests).

// attachControlHandlers registers every family of the daemon's own hub messages.
func (d *Daemon) attachControlHandlers() {
	d.attachObservedHandlers()
	d.attachTaskHandlers()
	d.attachPtyHandlers()
	d.attachGitHandlers()
	d.attachCheckpointHandlers()
	d.attachFSHandlers()
	d.attachStreamHandlers()
	d.attachExecHandlers()
	d.attachMiscHandlers()
}
