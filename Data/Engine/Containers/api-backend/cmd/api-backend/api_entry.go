//go:build !borealis_initial_db && (!borealis_c2 || !linux)

package main

func main() { runAPICommand() }
