package docker

import (
	"bytes"
	"io"
	"time"
)

const (
	resourceEvidenceLogMarker          = "ci-runner-resource-evidence-v1:"
	maximumResourceEvidenceLogLineSize = maximumResourceEvidenceBytes + len(resourceEvidenceLogMarker) + 64
)

type resourceEvidenceLogObserver struct {
	destination io.Writer
	line        []byte
	discardLine bool
	evidence    *ResourceEvidence
}

func newResourceEvidenceLogObserver(destination io.Writer) *resourceEvidenceLogObserver {
	return &resourceEvidenceLogObserver{destination: destination}
}

func (w *resourceEvidenceLogObserver) Write(content []byte) (int, error) {
	written, err := w.destination.Write(content)
	w.observe(content[:written])
	return written, err
}

func (w *resourceEvidenceLogObserver) observe(content []byte) {
	for len(content) > 0 {
		newline := bytes.IndexByte(content, '\n')
		if newline < 0 {
			w.appendLine(content)
			return
		}
		w.appendLine(content[:newline])
		w.completeLine()
		content = content[newline+1:]
	}
}

func (w *resourceEvidenceLogObserver) appendLine(content []byte) {
	if w.discardLine {
		return
	}
	if len(w.line)+len(content) > maximumResourceEvidenceLogLineSize {
		w.line = nil
		w.discardLine = true
		return
	}
	w.line = append(w.line, content...)
}

func (w *resourceEvidenceLogObserver) completeLine() {
	if !w.discardLine {
		if evidence, ok := parseResourceEvidenceLogLine(w.line); ok {
			w.evidence = &evidence
		}
	}
	w.line = w.line[:0]
	w.discardLine = false
}

func (w *resourceEvidenceLogObserver) lastEvidence() *ResourceEvidence { return w.evidence }

func parseResourceEvidenceLogLine(line []byte) (ResourceEvidence, bool) {
	line = bytes.TrimSuffix(line, []byte{'\r'})
	marker := []byte(resourceEvidenceLogMarker)
	if separator := bytes.IndexByte(line, ' '); separator > 0 && bytes.HasPrefix(line[separator+1:], marker) {
		if _, err := time.Parse(time.RFC3339Nano, string(line[:separator])); err == nil {
			line = line[separator+1:]
		}
	}
	if !bytes.HasPrefix(line, marker) {
		return ResourceEvidence{}, false
	}
	payload := line[len(marker):]
	evidence, err := ParseResourceEvidence(bytes.NewReader(payload))
	return evidence, err == nil
}
