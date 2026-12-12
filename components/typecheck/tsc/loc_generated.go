// particle's replacement for internal/diagnostics/loc_generated.go in
// TypeScript's source: English only. Particle's build reports
// diagnostics in English, so the 13 translated message catalogs
// TypeScript embeds there (1.2 MB compressed) are left out.
//
// Adapted from internal/diagnostics/loc_generated.go in TypeScript 7.1
// (github.com/microsoft/TypeScript, tsc module), Copyright (c)
// Microsoft Corporation, Apache-2.0. Changed: every locale but English
// is removed.

//go:build particle_tsc

package diagnostics

import "golang.org/x/text/language"

var matcher = language.NewMatcher([]language.Tag{language.English})

var localeFuncs = []func() map[Key]string{
	nil, // English (default)
}
