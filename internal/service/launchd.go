package service

import (
	"bytes"
	"encoding/xml"
	"strconv"
	"strings"
	"text/template"
)

// launchdPlist is the LaunchAgent definition for the daemon.
//
// KeepAlive with SuccessfulExit=false is the heart of the lifecycle: launchd
// restarts the daemon only when it exits with a non-zero status. A clean exit
// is how `overseer stop` leaves the daemon stopped, and a non-zero exit is how
// a reload asks launchd for the replacement daemon (which then adopts the
// tunnels the old one left running). ThrottleInterval keeps that replacement
// quick; launchd's default is ten seconds.
//
// PATH is recorded from the installing user's shell because launchd's default
// is /usr/bin:/bin:/usr/sbin:/sbin, which has neither Homebrew nor mise, and
// companion scripts call tools such as `op` and `openconnect` from there.
var launchdPlist = template.Must(template.New("plist").Funcs(template.FuncMap{"xml": escapeXML}).Parse(
	`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{xml .Label}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{xml .Program}}</string>
		<string>daemon</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>{{xml .EnvVar}}</key>
		<string>launchd</string>
{{- if .Path}}
		<key>PATH</key>
		<string>{{xml .Path}}</string>
{{- end}}
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>ThrottleInterval</key>
	<integer>2</integer>
	<key>StandardOutPath</key>
	<string>{{xml .LogPath}}</string>
	<key>StandardErrorPath</key>
	<string>{{xml .LogPath}}</string>
</dict>
</plist>
`))

// renderPlist produces the LaunchAgent plist that runs program as the daemon,
// logging to logPath and giving it the PATH of the installing shell.
func renderPlist(program, logPath, path string) ([]byte, error) {
	var buf bytes.Buffer
	err := launchdPlist.Execute(&buf, struct {
		Label, EnvVar, Program, LogPath, Path string
	}{Label, EnvVar, program, logPath, path})
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func escapeXML(s string) string {
	var buf bytes.Buffer
	xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// parseLaunchctlPrint reads the fields this package cares about from the
// output of `launchctl print gui/<uid>/<label>`, which is a loosely formatted
// block of "key = value" lines.
func parseLaunchctlPrint(out string) State {
	var st State
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		switch key {
		case "state":
			// Nested blocks (endpoints, event triggers) carry their own
			// "state = active" lines; the job's state is the first one.
			if st.Loaded {
				continue
			}
			st.Loaded = true
			st.Running = value == "running"
		case "pid":
			st.PID, _ = strconv.Atoi(value)
		case "program":
			st.Program = value
		case "last exit code":
			// Well-known codes are named after the number: "75: EX_TEMPFAIL".
			code, _, _ := strings.Cut(value, ":")
			st.LastExitCode, _ = strconv.Atoi(code)
		}
	}
	if !st.Running {
		st.PID = 0
	}
	return st
}
