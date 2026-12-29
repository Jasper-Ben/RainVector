// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// The Compose deployment is a production statement, and like the Helm chart
// it is allowed to state the fair-use rules of issue #51 but not to bend
// them: the MQTT session is named by the deployment (one broker session per
// name, so a shared or rolling name is a bug with two victims), the key is
// a mounted secret, and the fallback cadence is the release default — a
// loop aimed at the live endpoint would be clamped by the program anyway,
// but the deployment must not ask for faster.

type composeFile struct {
	Services map[string]struct {
		Command    []string `yaml:"command"`
		Secrets    []any    `yaml:"secrets"`
		Entrypoint []string `yaml:"entrypoint"`
	} `yaml:"services"`
	Secrets map[string]any `yaml:"secrets"`
}

func readCompose(t *testing.T, name string) composeFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "compose", name))
	if err != nil {
		t.Fatal(err)
	}
	var file composeFile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return file
}

func ingestCommand(t *testing.T, name string) []string {
	t.Helper()
	file := readCompose(t, name)
	ingest, ok := file.Services["ingest"]
	if !ok {
		t.Fatalf("%s names no ingest service", name)
	}
	return ingest.Command
}

func TestTheComposeIngestNamesItsSessionItsKeyAndItsPace(t *testing.T) {
	for _, name := range []string{"compose.yaml", "store-filesystem.yaml", "store-s3.yaml"} {
		command := ingestCommand(t, name)
		joined := strings.Join(command, "\n")

		at := indexOf(command, "--client-id")
		if at < 0 || at+1 >= len(command) {
			t.Errorf("%s passes --client-id with no value", name)
			continue
		}
		if !strings.Contains(command[at+1], "RAINVECTOR_INGEST_CLIENT_ID:?") {
			t.Errorf("%s lets the MQTT session name fall back instead of demanding a deployment-unique one: %s",
				name, command[at+1])
		}
		if !strings.Contains(joined, "--key-file") {
			t.Errorf("%s hands the ingest loop no secret-mounted key file", name)
		}

		if at := indexOf(command, "--poll-interval"); at >= 0 {
			wait, err := time.ParseDuration(command[at+1])
			if err != nil || wait < 5*time.Minute {
				t.Errorf("%s asks for a %s fallback poll against the live feed; the floor is five minutes", name, command[at+1])
			}
		}
	}

	file := readCompose(t, "compose.yaml")
	if _, ok := file.Secrets["knmi_open_data_api_key"]; !ok {
		t.Error("the Open Data key is not a deployment-provided secret file")
	}
}

func TestTheSmokeOverlayHurriesOnlyAtItsOwnFake(t *testing.T) {
	command := ingestCommand(t, filepath.Join("smoke", "compose.smoke.yaml"))
	at := indexOf(command, "--poll-interval")
	if at < 0 {
		t.Fatal("the smoke overlay's promise is a fast round against its fake provider")
	}
	wait, err := time.ParseDuration(command[at+1])
	if err == nil && wait < 5*time.Minute {
		if api := indexOf(command, "--api-url"); api < 0 || !strings.Contains(command[api+1], "127.0.0.1") {
			t.Errorf("the smoke overlay polls every %s against something that is not loopback: %s",
				wait, strconv.Quote(command[api+1]))
		}
	}
}

func indexOf(hay []string, needle string) int {
	for i, one := range hay {
		if one == needle || strings.HasPrefix(one, needle+"=") {
			return i
		}
	}
	return -1
}
