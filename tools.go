//go:build tools
// +build tools

package main

import (
	_ "github.com/nats-io/nats-server/v2"
	_ "github.com/nats-io/nats.go"
)
