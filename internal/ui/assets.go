// Package ui embeds artwork shared by the web console and desktop apps.
package ui

import "embed"

//go:embed *.svg desktop.css
var Assets embed.FS
