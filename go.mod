module capsulad

go 1.22.5

toolchain go1.22.6

require (
	capsulad/sdk v0.0.0
	github.com/BurntSushi/toml v1.4.0
	github.com/fsnotify/fsnotify v1.7.0
	github.com/godbus/dbus/v5 v5.2.0
	golang.org/x/crypto v0.27.0
	golang.org/x/mod v0.20.0
	golang.org/x/net v0.28.0
	golang.org/x/sys v0.27.0
	golang.org/x/term v0.24.0
	google.golang.org/grpc v1.67.1
	google.golang.org/protobuf v1.35.1
)

require (
	golang.org/x/text v0.18.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20240814211410-ddb44dafa142 // indirect
)

replace capsulad/sdk => ./sdk/go
