package main

import (
	"fmt"
	"os"

	"santa/internal/config"
)

func main() {
	path := os.Getenv("SANTA_CONFIG")
	if path == "" {
		path = "config.yaml"
	}
	if _, err := config.Load(path); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("ok")
}
