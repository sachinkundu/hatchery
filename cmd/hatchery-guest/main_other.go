//go:build !linux

package main

func main() {
	panic("hatchery-guest only runs on linux")
}
