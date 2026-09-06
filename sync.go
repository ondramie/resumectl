package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/fatih/color"
	"github.com/spf13/cobra"
)

var (
	syncDays          int
	syncAllCategories bool
	syncDryRun        bool
)

var syncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Sync job statuses from Gmail",
	Run:   runSync,
}

func init() {
	syncCmd.Flags().IntVar(&syncDays, "days", 90, "How many days back to search Gmail")
	syncCmd.Flags().BoolVar(&syncAllCategories, "all-categories", false, "Search all Gmail categories, not just Primary")
	syncCmd.Flags().BoolVar(&syncDryRun, "dry-run", false, "Show what would change without writing to the database")
}

const emailBatchSize = 40

type statusUpdate struct {
	JobID     int    `json:"job_id"`
	NewStatus string `json:"new_status"`
	Reason    string `json:"reason"`
}

func runSync(cmd *cobra.Command, args []string) {
	if err := InitDB(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	user, err := CurrentUser()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	svc, err := getGmailService()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Gmail auth error: %v\n", err)
		os.Exit(1)
	}

	all, err := ListJobs(user.ID, "", 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error loading jobs: %v\n", err)
		os.Exit(1)
	}

	var candidates []Job
	for _, j := range all {
		switch j.Status {
		case "new", "applied", "screening", "interview", "ghosted":
			candidates = append(candidates, j)
		}
	}

	if len(candidates) == 0 {
		fmt.Println("No open applications to sync.")
		return
	}

	fmt.Printf("Syncing %d open applications...\n", len(candidates))

	query := fmt.Sprintf(`(interview OR "job offer" OR "offer letter" OR "not moving forward" OR "we regret" OR "thank you for applying" OR "next steps" OR "phone screen" OR "unfortunately" OR "excited to move forward" OR "hired" OR "not selected") newer_than:%dd`, syncDays)
	if !syncAllCategories {
		query += " category:primary"
	}

	fmt.Println("Searching Gmail...")
	emails, err := fetchJobEmails(svc, query)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Gmail search error: %v\n", err)
		os.Exit(1)
	}

	if len(emails) == 0 {
		fmt.Println("No relevant emails found.")
		return
	}

	fmt.Printf("Found %d emails, classifying in batches of %d...\n", len(emails), emailBatchSize)

	var updates []statusUpdate
	for i := 0; i < len(emails); i += emailBatchSize {
		end := i + emailBatchSize
		if end > len(emails) {
			end = len(emails)
		}
		batchUpdates, err := classifyEmails(all, emails[i:end])
		if err != nil {
			fmt.Fprintf(os.Stderr, "classification error (emails %d-%d): %v\n", i, end, err)
			continue
		}
		updates = append(updates, batchUpdates...)
	}

	changed := 0
	for _, u := range updates {
		job := findJobByID(candidates, u.JobID)
		if job == nil || u.NewStatus == job.Status {
			continue
		}
		if !isForwardTransition(job.Status, u.NewStatus) {
			fmt.Printf("  %s skipping [%d] %s → %s (not a forward transition)\n", color.YellowString("!"), job.ID, job.Company, u.NewStatus)
			continue
		}
		if ambiguousCompanyNames[normalizeCompany(job.Company)] {
			fmt.Printf("  %s skipping [%d] %s → %s: company name is also a known ATS/job-board name, too ambiguous to auto-match (%q) — verify manually\n", color.YellowString("!"), job.ID, job.Company, u.NewStatus, u.Reason)
			continue
		}
		if !strings.Contains(normalizeCompany(u.Reason), normalizeCompany(job.Company)) {
			fmt.Printf("  %s skipping [%d] %s → %s: company not mentioned in reason (%q) — verify manually\n", color.YellowString("!"), job.ID, job.Company, u.NewStatus, u.Reason)
			continue
		}
		if !syncDryRun {
			if err := UpdateJobStatus(user.ID, u.JobID, u.NewStatus); err != nil {
				fmt.Fprintf(os.Stderr, "  error updating %s: %v\n", job.Company, err)
				continue
			}
		}
		job.Status = u.NewStatus
		statusFn := color.YellowString
		if u.NewStatus == "rejected" {
			statusFn = color.RedString
		} else if u.NewStatus == "interview" || u.NewStatus == "offer" || u.NewStatus == "applied" {
			statusFn = color.GreenString
		}
		arrow := color.CyanString("→")
		if syncDryRun {
			arrow = color.CyanString("[dry-run] →")
		}
		fmt.Printf("  %s [%d] %s → %s (%s)\n", arrow, job.ID, job.Company, statusFn(u.NewStatus), u.Reason)
		changed++
	}

	if changed == 0 {
		fmt.Println("No status changes detected.")
	}
}

var statusRank = map[string]int{"new": 0, "applied": 1, "screening": 2, "interview": 3, "offer": 4}

func isForwardTransition(current, next string) bool {
	if current == "rejected" || current == "withdrawn" {
		return false
	}
	if next == "rejected" {
		return true
	}
	curRank, curOK := statusRank[current]
	nextRank, nextOK := statusRank[next]
	return curOK && nextOK && nextRank > curRank
}

var ambiguousCompanyNames = map[string]bool{
	"ashby":           true,
	"gem":             true,
	"greenhouse":      true,
	"lever":           true,
	"workable":        true,
	"rippling":        true,
	"smartrecruiters": true,
	"ats":             true,
}

func normalizeCompany(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func findJobByID(jobs []Job, id int) *Job {
	for i := range jobs {
		if jobs[i].ID == id {
			return &jobs[i]
		}
	}
	return nil
}

func classifyEmails(jobs []Job, emails []EmailSummary) ([]statusUpdate, error) {
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		return nil, fmt.Errorf("ANTHROPIC_API_KEY not set")
	}

	var jobList strings.Builder
	for _, j := range jobs {
		jobList.WriteString(fmt.Sprintf("- ID %d: %s (%s), current status: %s\n", j.ID, j.Company, j.Title, j.Status))
	}

	var emailList strings.Builder
	for i, e := range emails {
		emailList.WriteString(fmt.Sprintf("[%d] From: %s\n    Subject: %s\n    Preview: %s\n\n", i+1, e.From, e.Subject, e.Snippet))
	}

	prompt := fmt.Sprintf(`You are analyzing job application emails to update statuses.

Tracked job applications:
%s
Recent emails:
%s
For each email that clearly indicates a status change for one of the tracked jobs, return an update.

Valid statuses: "applied" (application confirmation received — e.g. "thank you for applying"), "screening" (phone screen scheduled), "interview" (technical or onsite interview), "offer" (job offer received), "rejected" (rejection or not moving forward).

Rules:
- Only return an update when you are confident the email matches a tracked job
- Match on the actual hiring company mentioned in the email (subject/body/sender name), not the ATS platform that sent it — e.g. an email sent via Ashby or SmartRecruiters is about the company named in the email content, not a job literally titled "ashby" or "smartrecruiters"
- Skip ambiguous, automated, or newsletter-style emails
- Some tracked jobs are already at status "rejected" or "withdrawn" — they're listed for context only, do not return an update for them
- Only move a job forward (new → applied → screening → interview → offer), never backward. "rejected" can apply from any stage.

Return ONLY valid JSON array (no markdown, no reasoning, no text before or after):
[{"job_id": <id>, "new_status": "<status>", "reason": "<one short phrase>"}]

If no updates, return: []`, jobList.String(), emailList.String())

	reqBody := map[string]interface{}{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 4096,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
	}

	jsonBody, _ := json.Marshal(reqBody)
	req, _ := http.NewRequest("POST", "https://api.anthropic.com/v1/messages", bytes.NewBuffer(jsonBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("API error %d: %s", resp.StatusCode, string(body))
	}

	var apiResp struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return nil, err
	}
	if len(apiResp.Content) == 0 {
		return nil, fmt.Errorf("empty response")
	}

	text := strings.TrimSpace(apiResp.Content[0].Text)
	if strings.HasPrefix(text, "```") {
		if idx := strings.Index(text, "\n"); idx != -1 {
			text = text[idx+1:]
		}
		if idx := strings.LastIndex(text, "```"); idx != -1 {
			text = text[:idx]
		}
		text = strings.TrimSpace(text)
	}

	arrText, err := lastJSONArray(text)
	if err != nil {
		return nil, fmt.Errorf("parse error: %v\nRaw: %s", err, text)
	}

	var updates []statusUpdate
	if err := json.Unmarshal([]byte(arrText), &updates); err != nil {
		return nil, fmt.Errorf("parse error: %v\nRaw: %s", err, text)
	}
	return updates, nil
}

func lastJSONArray(text string) (string, error) {
	end := strings.LastIndex(text, "]")
	if end == -1 {
		return "", fmt.Errorf("no JSON array found")
	}
	depth := 0
	for i := end; i >= 0; i-- {
		switch text[i] {
		case ']':
			depth++
		case '[':
			depth--
			if depth == 0 {
				return text[i : end+1], nil
			}
		}
	}
	return "", fmt.Errorf("unbalanced JSON array")
}
