package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	serverVar       = "ORCHIVIO_URL"
	versionTimeout  = 3 * time.Second
	maxVersionBytes = 1 << 10
)

var version = "dev" // set by the build, the same for tool and server

// compareVersion fails if the server has another version, because it might
// read workflow files differently. Without an answer it only says so.
func compareVersion(server string, stderr io.Writer) error {
	other, err := serverVersion(server)
	if err != nil {
		fmt.Fprintf(stderr, "Server version not compared: %v\n", err)
		return nil
	}
	if other != version {
		return fmt.Errorf("orchivio is version %s, but the server is version %s: install the version of the server", version, other)
	}
	return nil
}

func serverVersion(server string) (string, error) {
	if server == "" {
		return "", fmt.Errorf("no server configured, set %s or --server", serverVar)
	}
	base, err := url.Parse(server)
	if err != nil || base.Host == "" {
		return "", errors.New("the server address is not a URL like https://orchivio.example.com")
	}
	address := base.JoinPath("version")
	client := http.Client{Timeout: versionTimeout}
	resp, err := client.Get(address.String())
	if err != nil {
		return "", err // names the address without the password
	}
	defer resp.Body.Close()
	var body struct{ Version string }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, maxVersionBytes)).Decode(&body) != nil || body.Version == "" {
		return "", fmt.Errorf("%s gave no version (status %d)", address.Redacted(), resp.StatusCode)
	}
	return body.Version, nil
}
