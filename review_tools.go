package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"strings"
	"time"
)

type toolRunner func(string, ...string) ([]byte, error)

func runTool(name string, args ...string) ([]byte, error) {
	timeout := 15 * time.Second
	if len(args) > 1 && (args[1] == "delete" || (len(args) > 3 && args[3] == "prune")) {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// launchd does not include the usual Docker Desktop or Homebrew paths.
	if runtime.GOOS == "darwin" && name == "docker" {
		if _, err := exec.LookPath(name); err != nil {
			for _, candidate := range []string{"/usr/local/bin/docker", "/opt/homebrew/bin/docker", "/Applications/Docker.app/Contents/Resources/bin/docker"} {
				if _, err := exec.LookPath(candidate); err == nil {
					name = candidate
					break
				}
			}
		}
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	cmd.Dir = "/"
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "GIT_") && !strings.HasPrefix(env, "DOCKER_") && !strings.HasPrefix(env, "BUILDX_") && !strings.HasPrefix(env, "BUILDKIT_") {
			cmd.Env = append(cmd.Env, env)
		}
	}
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return data, err
}

func (v *inventory) external() {
	found := false
	for _, socket := range []string{path.Join(v.home.Name(), ".docker/run/docker.sock"), path.Join(v.home.Name(), ".docker/desktop/docker.sock"), "/var/run/docker.sock", fmt.Sprintf("/run/user/%d/docker.sock", os.Geteuid())} {
		if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
			found = true
			v.docker("unix://" + socket)
			break
		}
	}
	if !found {
		v.note("Docker · no local engine socket found")
	}
	if runtime.GOOS == "darwin" {
		v.simulators()
	}
}

func (v *inventory) docker(host string) {
	before := len(v.items)
	data, err := v.tool("docker", "--host", host, "system", "df", "--format", "{{json .}}")
	if err != nil {
		v.note("Docker inventory unavailable (%v)", err)
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var row struct{ Type, Reclaimable string }
		if json.Unmarshal([]byte(line), &row) != nil {
			v.note("Docker returned an unrecognized inventory")
			return
		}
		if row.Reclaimable == "" || strings.HasPrefix(row.Reclaimable, "0B") {
			continue
		}
		var group, scope string
		switch row.Type {
		case "Images":
			group = "image"
			scope = "dangling images only · may include local builds"
		case "Build Cache":
			group = "builder"
			scope = "unused build cache"
		default:
			continue
		}
		v.items = append(v.items, finding{kind: "docker", name: scope, bytes: -1, detail: fmt.Sprintf("Docker reports %q across all ages · prune only entries older than %d days", row.Reclaimable, v.days), action: group, fingerprint: host})
	}
	if before == len(v.items) {
		v.note("Docker · no reclaimable images or build cache reported")
	}
}

var udid = regexp.MustCompile("(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$")

func (v *inventory) simulators() {
	data, err := v.tool("/usr/bin/xcrun", "simctl", "list", "devices", "--json")
	if err != nil {
		v.note("Xcode simulator inventory unavailable (%v)", err)
		return
	}
	var list struct {
		Devices map[string][]struct {
			Name, UDID, State, DataPath string
			IsAvailable                 *bool
			DataPathSize                int64
		}
	}
	if json.Unmarshal(data, &list) != nil || list.Devices == nil {
		v.note("Xcode returned an unrecognized inventory")
		return
	}
	count := 0
	for _, devices := range list.Devices {
		for _, d := range devices {
			if d.IsAvailable == nil || *d.IsAvailable || d.State != "Shutdown" || !udid.MatchString(d.UDID) {
				continue
			}
			rel := "Library/Developer/CoreSimulator/Devices/" + d.UDID
			if d.DataPath != path.Join(v.home.Name(), rel, "data") {
				continue
			}
			dir, err := openDir(v.home, rel)
			if err != nil {
				continue
			}
			info, err := dir.Stat(".")
			dataDir, dataErr := dir.Lstat("data")
			plist, plistErr := dir.Lstat("device.plist")
			dir.Close()
			if err != nil || dataErr != nil || !dataDir.IsDir() || plistErr != nil || !plist.Mode().IsRegular() {
				continue
			}
			count++
			f := finding{kind: "simulator", name: d.Name + " " + d.UDID, detail: "unavailable · deletes this device and its app data", bytes: d.DataPathSize, fingerprint: d.UDID}
			if f.bytes <= 0 {
				f.bytes = -1
			}
			if info.ModTime().Before(v.cutoff) && dataDir.ModTime().Before(v.cutoff) && plist.ModTime().Before(v.cutoff) {
				f.action = "device"
			} else {
				f.detail = "unavailable but recently changed · protected"
			}
			v.items = append(v.items, f)
		}
	}
	v.note("Xcode · %d unavailable shutdown devices in default location", count)
}

func (v *inventory) cleanExternal(f finding, out io.Writer) error {
	var data []byte
	var err error
	switch f.action {
	case "image", "builder":
		args := []string{"--host", f.fingerprint, f.action, "prune", "--force", "--filter", fmt.Sprintf("until=%dh", 24*v.days)}
		if f.action == "builder" {
			args = append(args, "--all")
		}
		data, err = v.tool("docker", args...)
	case "device":
		data, err = v.tool("/usr/bin/xcrun", "simctl", "delete", f.fingerprint)
	default:
		return fmt.Errorf("unsupported action")
	}
	if err != nil {
		return fmt.Errorf("cleanup failed or incomplete: %w", err)
	}
	fmt.Fprintf(out, "Cleanup finished for %q. %s\n", f.name, strings.TrimSpace(string(data)))
	return nil
}
