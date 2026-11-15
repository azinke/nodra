module example.com/nodra-external

go 1.24

require github.com/azinke/nodra v0.0.0

require golang.org/x/sys v0.31.0 // indirect

replace github.com/azinke/nodra => ../..
