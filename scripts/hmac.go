//go:build ignore

// Hmac prints the hex HMAC-SHA256 of standard input with the key taken from
// the KEY environment variable, for scripts/smoke.sh:
//
//	go build -o "$tmp/hmac" scripts/hmac.go
//	"$tmp/hmac" <body.json
//
// The key comes from the environment, not from the command line, where ps
// would show it (openssl dgst -hmac takes it only as an argument). It uses
// crypto/hmac directly, not internal/sign: smoke must check the server's
// signatures independently of the server's own code. The ignore build tag
// keeps it out of ./... (lint, tests, coverage).
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

func main() {
	key, ok := os.LookupEnv("KEY")
	if !ok || key == "" {
		fmt.Fprintln(os.Stderr, "hmac: KEY is not set")
		os.Exit(2)
	}
	mac := hmac.New(sha256.New, []byte(key))
	if _, err := io.Copy(mac, os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, "hmac:", err)
		os.Exit(1)
	}
	fmt.Println(hex.EncodeToString(mac.Sum(nil)))
}
