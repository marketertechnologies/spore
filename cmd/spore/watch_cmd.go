package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/task"
	"github.com/versality/spore/internal/watch"
)

// watchTell delivers a watcher's envelope. task.Tell writes a
// coordinator-bound envelope straight into the coordinator inbox the
// Stop-hook watcher wakes on, so a headless watcher (systemd timer, no
// Claude session) needs no separate poke to wake an idle coordinator.
func watchTell(slug, msg string) error {
	return task.Tell(slug, msg)
}

func runWatch(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: spore watch <prs|releases|slack|slack-set-thread> [--project-root DIR] [--dry-run]")
		return 1
	}
	switch args[0] {
	case "prs":
		return runWatchPRs(args)
	case "releases":
		return runWatchReleases(args)
	case "slack":
		return runWatchSlack(args)
	case "slack-set-thread":
		return runWatchSlackSetThread(args)
	default:
		fmt.Fprintln(os.Stderr, "usage: spore watch <prs|releases|slack|slack-set-thread> [--project-root DIR] [--dry-run]")
		return 1
	}
}

func runWatchPRs(args []string) int {
	fs := flag.NewFlagSet("watch prs", flag.ExitOnError)
	root := fs.String("project-root", "", "project root (default: cwd)")
	dryRun := fs.Bool("dry-run", false, "report without telling or saving state")
	_ = fs.Parse(args[1:])

	cwd, project, code := watchContext(*root)
	if code != 0 {
		return code
	}
	rep, err := watch.Run(cwd, project, *dryRun, watchTell)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore watch: %v\n", err)
		return 1
	}
	fmt.Printf("pr-watch %s: %d alert(s), %d already-seen\n", project, rep.Alerts, rep.Skipped)
	return 0
}

func runWatchReleases(args []string) int {
	fs := flag.NewFlagSet("watch releases", flag.ExitOnError)
	root := fs.String("project-root", "", "project root (default: cwd)")
	dryRun := fs.Bool("dry-run", false, "report without telling, poking, or saving state")
	_ = fs.Parse(args[1:])

	cwd, project, code := watchContext(*root)
	if code != 0 {
		return code
	}
	// tell delivers the envelope to a coordinator project's message inbox;
	// poke wakes that coordinator's headless watch. Both are project-name
	// addressed so the configurable coordinator list reaches OTHER projects,
	// not only the host.
	tell := func(coord, msg string) error { return task.TellProject(coord, "coordinator", msg) }
	poke := func(coord string) error { return hooks.NotifyCoordinator(coord) }
	rep, err := watch.RunReleases(cwd, project, *dryRun, tell, poke)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore watch: %v\n", err)
		return 1
	}
	fmt.Printf("release-watch %s: %d poke(s), %d repo(s) unchanged\n", project, rep.Pokes, rep.Unchanged)
	return 0
}

func runWatchSlack(args []string) int {
	fs := flag.NewFlagSet("watch slack", flag.ExitOnError)
	root := fs.String("project-root", "", "project root (default: cwd)")
	dryRun := fs.Bool("dry-run", false, "report without telling or saving state")
	_ = fs.Parse(args[1:])

	cwd, project, code := watchContext(*root)
	if code != 0 {
		return code
	}
	tell := watchTell
	taskActive := func(tasksDir, slug string) (bool, error) {
		metas, err := task.List(tasksDir)
		if err != nil {
			return false, err
		}
		for _, m := range metas {
			if m.Slug == slug {
				return m.Status == "active", nil
			}
		}
		return false, nil
	}
	rep, err := watch.RunSlack(cwd, project, *dryRun, time.Now(), tell, taskActive)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore watch: %v\n", err)
		return 1
	}
	fmt.Printf("slack-watch %s: %d new thread(s), %d repl(y/ies) relayed, %d thread(s) pruned\n",
		project, rep.NewThreads, rep.RepliesRelayed, rep.Pruned)
	return 0
}

func runWatchSlackSetThread(args []string) int {
	fs := flag.NewFlagSet("watch slack-set-thread", flag.ExitOnError)
	root := fs.String("project-root", "", "project root (default: cwd)")
	_ = fs.Parse(args[1:])
	rest := fs.Args()
	if len(rest) != 2 {
		fmt.Fprintln(os.Stderr, "usage: spore watch slack-set-thread [--project-root DIR] <thread_ts> <task_slug>")
		return 1
	}
	threadTS, taskSlug := rest[0], rest[1]

	_, project, code := watchContext(*root)
	if code != 0 {
		return code
	}
	st, err := watch.LoadSlackState(project)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore watch: %v\n", err)
		return 1
	}
	if _, ok := st.Threads[threadTS]; !ok {
		fmt.Fprintf(os.Stderr, "spore watch: unknown thread %s (not currently tracked)\n", threadTS)
		return 1
	}
	st.SetTaskSlug(threadTS, taskSlug)
	if err := st.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "spore watch: %v\n", err)
		return 1
	}
	fmt.Printf("slack-watch %s: thread %s -> %s\n", project, threadTS, taskSlug)
	return 0
}

// watchContext resolves the working dir and project name for a watch run,
// chdir-ing to root first when set. A non-zero return is the exit code.
func watchContext(root string) (cwd, project string, code int) {
	if root != "" {
		if err := os.Chdir(root); err != nil {
			fmt.Fprintf(os.Stderr, "spore watch: %v\n", err)
			return "", "", 1
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore watch: %v\n", err)
		return "", "", 1
	}
	project, err = task.ProjectName(cwd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore watch: %v\n", err)
		return "", "", 1
	}
	return cwd, project, 0
}
