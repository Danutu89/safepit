// Package version holds the one version every program of this repository
// reports: `sp version`, /healthz, MCP, the nodes and the guest agents.
package version

// Version is what a build without VERSION= reports. A var, not a const: make
// sets it with -X when VERSION is given, as a release does from its tag.
var Version = "0.1.0"
