package controllers

import (
	"os"
	"strings"
)

// envOn reports whether an on/off switch environment variable is turned on.
func envOn(k string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "true", "1", "on", "yes":
		return true
	}
	return false
}
