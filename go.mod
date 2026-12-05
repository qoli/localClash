module localclash

go 1.24.0

require (
	github.com/andybalholm/brotli v1.1.1
	github.com/coder/websocket v1.8.15
	github.com/pion/stun/v3 v3.1.6
	go.etcd.io/bbolt v1.4.3
	golang.org/x/net v0.49.0
	google.golang.org/protobuf v1.36.8
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/pion/dtls/v3 v3.1.4 // indirect
	github.com/pion/logging v0.2.4 // indirect
	github.com/pion/transport/v4 v4.0.2 // indirect
	github.com/wlynxg/anet v0.0.5 // indirect
	golang.org/x/crypto v0.48.0 // indirect
	golang.org/x/sys v0.41.0 // indirect
)

// Bound the v3.0.1 emitter queue for large generated configs (go-yaml/yaml#873).
replace gopkg.in/yaml.v3 => github.com/vjorlikowski/yaml/v3 v3.0.2-0.20220714132059-a24d571ad76b
