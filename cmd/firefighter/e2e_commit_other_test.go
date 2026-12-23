//go:build !windows

package main

func orphanHog(string, string) int { return 0 } // Job Objects are Windows only
