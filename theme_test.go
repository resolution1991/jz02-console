package main

import (
	"regexp"
	"testing"
)

// The device's selected palette is shared by setup, session, module and error views.
func TestDeviceTheme(t *testing.T) {
	css, err := ui.ReadFile("ui/style.css")
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"color-scheme": "dark",
		"--canvas":     "#0e0c0e",
		"--surface":    "#19161a",
		"--accent":     "#a71757",
	} {
		property := regexp.MustCompile("(?m)^\\s*" + key + "\\s*:\\s*" + value + "\\s*;")
		if !property.Match(css) {
			t.Errorf("expected %s to use the device theme value %s", key, value)
		}
	}
}
