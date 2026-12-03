// Package migrations embeds the service's schema migrations, generated from
// the verified SQL of the Tender Service LLD in its verified load order.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
