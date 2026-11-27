package templates

import _ "embed"

//go:embed index.html
var IndexHTML string

//go:embed app.css
var AppCSS string

//go:embed app.js
var AppJS string

//go:embed vendor/alpine-3.13.3.min.js
var AlpineJS string
