package main

import (
	"fmt"
	"os"

	"github.com/fatih/color"
	"github.com/spf13/cobra"
)

var ghostDays int

var ghostCmd = &cobra.Command{
	Use:   "ghost",
	Short: "Mark long-silent applications as ghosted",
	Run:   runGhost,
}

func init() {
	ghostCmd.Flags().IntVar(&ghostDays, "days", 90, "Days since application with no update before marking ghosted")
}

func runGhost(cmd *cobra.Command, args []string) {
	if err := InitDB(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	user, err := CurrentUser()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	rows, err := db.Query(`
		SELECT id, company, title, EXTRACT(DAY FROM NOW() - applied_at)::INTEGER
		FROM jobs
		WHERE user_id = $1
			AND status IN ('applied', 'screening', 'interview')
			AND applied_at IS NOT NULL
			AND applied_at < NOW() - ($2 || ' days')::interval
		ORDER BY applied_at ASC
	`, user.ID, ghostDays)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error querying stale jobs: %v\n", err)
		os.Exit(1)
	}

	type stale struct {
		id      int
		company string
		title   string
		days    int
	}
	var jobs []stale
	for rows.Next() {
		var s stale
		if err := rows.Scan(&s.id, &s.company, &s.title, &s.days); err != nil {
			rows.Close()
			fmt.Fprintf(os.Stderr, "error scanning row: %v\n", err)
			os.Exit(1)
		}
		jobs = append(jobs, s)
	}
	rows.Close()

	if len(jobs) == 0 {
		fmt.Printf("No applications silent for %d+ days.\n", ghostDays)
		return
	}

	for _, j := range jobs {
		if err := UpdateJobStatus(user.ID, j.id, "ghosted"); err != nil {
			fmt.Fprintf(os.Stderr, "  error updating %s: %v\n", j.company, err)
			continue
		}
		fmt.Printf("  %s %s — %s (%s, %d days silent)\n",
			color.YellowString("→"), j.company, truncate(j.title, 40), color.YellowString("ghosted"), j.days)
	}
	fmt.Printf("\n%d application(s) marked ghosted.\n", len(jobs))
}
