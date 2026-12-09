// Package routing decides, from inputs the hub gathers, where and on what a piece of
// work runs: machine selection (the selector's hard filters and placement rules, then
// the placement scorer), the provider index of disabled agents and accounts with the
// provider decision it gives, and the routing policy's evaluator that picks an agent,
// account and model for a stage. Nothing here holds state or reaches the hub.
package routing
