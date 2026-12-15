package watch

import (
	"fmt"
	"strings"
)

// stopKeyPrefix keeps release-stop keys apart from check keys, which all
// start with a PR number.
const stopKeyPrefix = "stopped:"

func StopKey(repo, sha, description string) string {
	return stopKeyPrefix + repo + ":" + sha + ":" + description
}

// scanStops alerts once per (repo, head sha, description) for a failure
// status with cfg.StoppedContext on an open release PR head in
// cfg.StoppedRepos. It marks in live every stop key whose PR head is still
// open, and every key of a repo it could not list, so a transient error never
// prunes a key and re-alerts the same stop.
func scanStops(projectRoot string, cfg Config, st *State, live map[string]bool, rep *Report) (alerts []prAlert, errs int, lastErr error) {
	if cfg.StoppedContext == "" {
		return nil, 0, nil
	}
	keepLive := func(prefix string) {
		for k := range st.Seen {
			if strings.HasPrefix(k, prefix) {
				live[k] = true
			}
		}
	}
	for _, repo := range cfg.StoppedRepos {
		prs, err := ReleasePRs(projectRoot, repo)
		if err != nil {
			errs++
			lastErr = err
			keepLive(stopKeyPrefix + repo + ":")
			continue
		}
		for _, pr := range prs {
			keepLive(stopKeyPrefix + repo + ":" + pr.HeadSHA + ":")
			statuses, err := CommitStatuses(projectRoot, repo, pr.HeadSHA)
			if err != nil {
				errs++
				lastErr = err
				continue
			}
			for _, s := range statuses {
				if s.Context != cfg.StoppedContext || s.State != "failure" {
					continue
				}
				k := StopKey(repo, pr.HeadSHA, s.Description)
				live[k] = true
				if st.SeenKey(k) {
					rep.Skipped++
					continue
				}
				alerts = append(alerts, prAlert{[]string{k}, fmt.Sprintf(
					"pr-watch: one-click release stopped on %s PR #%d (%s)\n  %s\n  run: %s\npr: %s",
					repo, pr.Number, pr.Branch, s.Description, s.TargetURL, pr.URL)})
			}
		}
	}
	return alerts, errs, lastErr
}
