package main

import (
	"bufio"
	"net/http"
	"strconv"
	"strings"
)

// metrics reads the counters a node exports at /metrics. Only series
// without labels are kept; the scenarios report how each counter moved.
type metrics struct {
	url    string
	client *http.Client
}

func (m *metrics) snapshot() map[string]float64 {
	values := map[string]float64{}
	if m == nil {
		return values
	}
	response, err := m.client.Get(m.url)
	if err != nil {
		return values
	}
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || line[0] == '#' || strings.Contains(line, "{") {
			continue
		}
		name, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if parsed, err := strconv.ParseFloat(value, 64); err == nil {
			values[name] = parsed
		}
	}
	return values
}

// counterDelta reports the counters that moved between two snapshots.
func counterDelta(before, after map[string]float64) map[string]float64 {
	delta := map[string]float64{}
	for name, value := range after {
		if !strings.HasSuffix(name, "_total") {
			continue
		}
		if moved := value - before[name]; moved != 0 {
			delta[name] = moved
		}
	}
	return delta
}
