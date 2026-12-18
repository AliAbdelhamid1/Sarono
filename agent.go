package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const label = "local.sarono.monitor"
const plist = label + ".plist"

func agentXML(executable string, p policy) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>` + label + `</string>
<key>RunAtLoad</key><true/>
<key>StartInterval</key><integer>300</integer>
<key>ProcessType</key><string>Background</string>
<key>LowPriorityIO</key><true/>
<key>ProgramArguments</key><array>
`)
	args := []string{executable, "check", "--notify", "--min-free", strconv.FormatInt(p.Minimum/gib, 10), "--days", strconv.Itoa(p.Days), "--auto=" + strings.Join(p.Auto, ",")}
	if p.Deep {
		args = append(args, "--deep")
	}
	if p.TempHours > 0 {
		args = append(args, "--temp-hours", strconv.Itoa(p.TempHours))
	}
	for _, arg := range args {
		b.WriteString("<string>")
		xml.EscapeText(&b, []byte(arg))
		b.WriteString("</string>\n")
	}
	b.WriteString("</array></dict></plist>\n")
	return b.Bytes()
}

func launchctl(args ...string) error {
	output, err := exec.Command("/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %w (%s)", args[0], err, strings.TrimSpace(string(output)))
	}
	return nil
}

func agent(home *os.Root, p policy, enable bool) error {
	const rel = "Library/LaunchAgents"
	if enable {
		if err := home.Mkdir(rel, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	dir, err := openDir(home, rel)
	if err != nil {
		return err
	}
	defer dir.Close()
	target := filepath.Join(home.Name(), rel, plist)
	domain := fmt.Sprintf("gui/%d", os.Geteuid())
	if !enable {
		info, err := dir.Lstat(plist)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("unexpected launch agent file")
		}
		data, err := dir.ReadFile(plist)
		if err != nil {
			return err
		}
		if !bytes.Contains(data, []byte("<key>Label</key><string>"+label+"</string>")) {
			return errors.New("unrecognized launch agent")
		}
		if err = launchctl("bootout", domain+"/"+label); err != nil && launchctl("print", domain+"/"+label) == nil {
			return err
		}
		return dir.Remove(plist)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.Contains(exe, "/go-build") {
		return errors.New("build a permanent binary before enabling")
	}
	f, err := dir.OpenFile(plist, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return errors.New("already installed, run sarono disable before changing settings")
	}
	if err != nil {
		return err
	}
	_, err = f.Write(agentXML(exe, p))
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = launchctl("bootstrap", domain, target)
	}
	if err != nil {
		dir.Remove(plist)
	}
	return err
}

func desktop(message string) error {
	const script = `on run argv
display notification (item 1 of argv) with title "Sarono"
end run`
	return exec.Command("/usr/bin/osascript", "-e", script, message).Run()
}
