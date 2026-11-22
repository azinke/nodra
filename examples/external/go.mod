module example.com/nodra-external

go 1.26.0

require github.com/azinke/nodra v0.0.0

require (
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/term v0.48.0 // indirect
)

replace github.com/azinke/nodra => ../..
