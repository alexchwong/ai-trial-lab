package ops

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var buildProgressLine = regexp.MustCompile(`^#([0-9]{1,5}) (.{1,500})$`)
var buildProgressDuration = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)s$`)

// railpackProgress emits a bounded timing trace into the existing Windows
// supervisor log. The trace contains fixed phase names and numbers only.
type railpackProgress struct {
	boundedBuildLog
	operation string
	line      []byte
	oversize  bool
	count     int
	steps     map[string]string
}

func (p *railpackProgress) Write(chunk []byte) (int, error) {
	n, _ := p.boundedBuildLog.Write(chunk)
	for len(chunk) != 0 && p.count < 250 {
		part, rest, newline := bytes.Cut(chunk, []byte{'\n'})
		if !p.oversize && len(p.line)+len(part) <= 512 {
			p.line = append(p.line, part...)
		} else {
			p.oversize = true
		}
		if newline {
			if !p.oversize {
				p.observe(strings.TrimSuffix(string(p.line), "\r"))
			}
			p.line = p.line[:0]
			p.oversize = false
		}
		chunk = rest
	}
	return n, nil
}

func (p *railpackProgress) observe(line string) {
	match := buildProgressLine.FindStringSubmatch(line)
	if match == nil {
		return
	}
	id, info := match[1], match[2]
	event, duration := "start", "-"
	phase := p.steps[id]
	switch {
	case strings.HasPrefix(info, "extracting sha256:"), strings.HasPrefix(info, "downloading sha256:"):
		phase = "base_transfer"
		if strings.HasPrefix(info, "extracting") {
			phase = "base_extract"
		}
		completed := strings.HasSuffix(info, " done")
		fields := strings.Fields(strings.TrimSuffix(info, " done"))
		if n := buildProgressDuration.FindStringSubmatch(fields[len(fields)-1]); n != nil {
			event, duration = "observed", n[1]
			if completed {
				event = "complete"
			}
		}
	case strings.HasPrefix(info, "DONE "):
		if n := buildProgressDuration.FindStringSubmatch(strings.TrimPrefix(info, "DONE ")); n != nil {
			event, duration = "complete", n[1]
		}
	case strings.HasPrefix(info, "install mise packages"):
		phase = "install_runtime"
	case strings.Contains(info, "npm install"), strings.Contains(info, "npm ci"):
		phase = "install_package"
	case strings.HasPrefix(info, "exporting"):
		phase = "export"
	case strings.HasPrefix(info, "copy "), strings.HasPrefix(info, "create mise config"),
		strings.HasPrefix(info, "mkdir "), strings.HasPrefix(info, "[stage-"):
		phase = "snapshot_step"
	default:
		return
	}
	if phase == "" {
		return
	}
	if event == "start" && phase != "base_extract" && phase != "base_transfer" {
		if p.steps[id] == phase {
			return
		}
		p.steps[id] = phase
	}
	p.count++
	fmt.Printf("ATL_RAILPACK_BUILDKIT %s operation=%s vertex=%s phase=%s event=%s duration_seconds=%s\n",
		time.Now().UTC().Format(time.RFC3339Nano), p.operation, id, phase, event, duration)
}
