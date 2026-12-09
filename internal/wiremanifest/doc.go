// Package wiremanifest guards the hand-written TypeScript models in web/ against
// drift from the Go wire types. Its test parses the Go sources of the packages
// whose JSON the hub sends the web, records every JSON struct (field names,
// optionality, Go type) and every string enum (its const members) in
// web/src/core/models/wire-manifest.json, and fails when that file is stale
// (go test ./internal/wiremanifest -update rewrites it). The web spec
// src/core/models/wire-manifest.spec.ts checks the TypeScript models against it.
package wiremanifest
