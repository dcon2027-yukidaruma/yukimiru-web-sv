package api

import (
	"errors"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type viewQuery struct {
	metricName string
	metric     viewMetric
	period     viewRange
	state      string
	page       int
	mode       string
	hasSince   bool
	since      uint64
	step       int64
	known      map[time.Time]bool
}

func parseViewQuery(query url.Values, current selection) (viewQuery, error) {
	metricName := query.Get("metric")
	metric, ok := viewMetrics[metricName]
	if !ok {
		return viewQuery{}, errors.New("invalid history metric")
	}
	state := query.Get("state")
	if state == "" {
		state = "all"
	}
	if !slices.Contains([]string{"all", "ok", "uncalibrated", "not_connected", "read_error", "missing"}, state) {
		return viewQuery{}, errors.New("invalid history state")
	}
	if query.Has("cursor") || query.Has("before") || query.Has("keys") || query.Has("sync") {
		return viewQuery{}, errors.New("invalid history view")
	}
	period, err := parseHistoryQuery(query, current)
	if err != nil {
		return viewQuery{}, err
	}
	page := 0
	if query.Has("page") {
		page, err = strconv.Atoi(query.Get("page"))
		if err != nil || page < 0 || page > math.MaxInt32/viewPageSize {
			return viewQuery{}, errors.New("invalid history page")
		}
	}
	mode := query.Get("mode")
	if mode != "" && mode != "page" && mode != "check" {
		return viewQuery{}, errors.New("invalid history view mode")
	}
	viewPeriod := viewRange{start: period.start, end: period.end}
	if query.Has("anchor") {
		viewPeriod.anchor, err = time.Parse(time.RFC3339Nano, query.Get("anchor"))
		if err != nil || mode != "page" {
			return viewQuery{}, errors.New("invalid history anchor")
		}
	}
	if query.Has("snapshot") {
		snapshot, parseErr := strconv.ParseUint(query.Get("snapshot"), 10, 64)
		if parseErr != nil || mode != "page" {
			return viewQuery{}, errors.New("invalid history snapshot")
		}
		viewPeriod.snapshot = &snapshot
	}
	var since uint64
	var previousStep int64
	hasSince := query.Has("since")
	if hasSince {
		since, err = strconv.ParseUint(query.Get("since"), 10, 64)
		if err != nil {
			return viewQuery{}, errors.New("invalid history revision")
		}
		previousStep, err = strconv.ParseInt(query.Get("step"), 10, 64)
		if err != nil || previousStep < 1 {
			return viewQuery{}, errors.New("invalid history step")
		}
	}
	var known map[time.Time]bool
	if query.Has("known") {
		known = map[time.Time]bool{}
		if mode != "" || !hasSince {
			return viewQuery{}, errors.New("invalid history page keys")
		}
		if raw := query.Get("known"); raw != "" {
			keys := strings.Split(raw, ",")
			if len(keys) > viewPageSize {
				return viewQuery{}, errors.New("invalid history page keys")
			}
			for _, key := range keys {
				at, parseErr := time.Parse(time.RFC3339Nano, key)
				if parseErr != nil || known[at.UTC()] {
					return viewQuery{}, errors.New("invalid history page keys")
				}
				known[at.UTC()] = true
			}
		}
	}
	return viewQuery{
		metricName: metricName,
		metric:     metric,
		period:     viewPeriod,
		state:      state,
		page:       page,
		mode:       mode,
		hasSince:   hasSince,
		since:      since,
		step:       previousStep,
		known:      known,
	}, nil
}
