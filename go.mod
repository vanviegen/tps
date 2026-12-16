module github.com/vanviegen/tps

go 1.27.1

require (
	github.com/coder/websocket v1.8.15
	github.com/vanviegen/podnester v0.0.0
	golang.org/x/crypto v0.62.0
)

require golang.org/x/sys v0.51.0 // indirect

replace github.com/vanviegen/podnester => ./podnester
