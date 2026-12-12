package assets

import "embed"

// Dashboard embeds the unbundled static HTML, CSS, and ES module dashboard under dashboard/.
//
//go:embed all:dashboard
var Dashboard embed.FS

// Skills embeds the bundled fleet and fleet-run agent skill directories under skills/.
//
//go:embed all:skills
var Skills embed.FS
