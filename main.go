package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"
)

func init() {
	godotenv.Load()
	if exe, err := os.Executable(); err == nil {
		godotenv.Load(filepath.Join(filepath.Dir(exe), ".env"))
	}
	home, _ := os.UserHomeDir()
	godotenv.Load(filepath.Join(home, ".resumectl", ".env"))
}

var (
	resumePath      string
	jobFile         string
	companyName     string
	maxIterations   int
	targetScore     int
	modelName       string
	withCoverLetter bool
)

type JobInfo struct {
	Company     string
	Title       string
	ReqID       string
	Description string
}

type MatchResult struct {
	Score         int      `json:"score"`
	StrongMatches []string `json:"strong_matches"`
	Gaps          []string `json:"gaps"`
	TailoredLatex string   `json:"tailored_latex"`
}

func main() {
	var rootCmd = &cobra.Command{
		Use:   "resumectl",
		Short: "Self-custodial job hunting. You own your data.",
	}

	var matchCmd = &cobra.Command{
		Use:   "match [job-url]",
		Short: "Match resume against a job posting URL or file",
		Args:  cobra.MaximumNArgs(1),
		Run:   runMatch,
	}
	matchCmd.Flags().StringVarP(&resumePath, "resume", "r", "resume.template.data-platform.tex", "Path to resume LaTeX file")
	matchCmd.Flags().StringVarP(&jobFile, "file", "f", "", "Path to job description text file (instead of URL)")
	matchCmd.Flags().StringVarP(&companyName, "company", "c", "", "Override company name")
	matchCmd.Flags().IntVarP(&maxIterations, "iterations", "i", 3, "Max iterations to improve score")
	matchCmd.Flags().IntVarP(&targetScore, "target", "t", 85, "Target score to stop iterating")
	matchCmd.Flags().StringVarP(&modelName, "model", "m", "claude-sonnet-4-6", "Anthropic model to use")
	matchCmd.Flags().BoolVar(&withCoverLetter, "cover-letter", false, "Also generate a cover letter")
	rootCmd.AddCommand(matchCmd)

	var listCmd = &cobra.Command{
		Use:   "list",
		Short: "List saved jobs from database",
		Run:   runList,
	}
	listCmd.Flags().String("status", "", "Filter by status (new, applied, screening, interview, offer, rejected)")
	listCmd.Flags().Int("min-score", 0, "Filter by minimum score")
	rootCmd.AddCommand(listCmd)

	var pdfCmd = &cobra.Command{
		Use:   "pdf [results-dir]",
		Short: "Compile resume.tex to PDF using tectonic",
		Args:  cobra.ExactArgs(1),
		Run:   runPdf,
	}
	rootCmd.AddCommand(pdfCmd)

	scanCmd.Flags().StringVarP(&resumePath, "resume", "r", "resume.template.data-platform.tex", "Path to resume LaTeX file")
	rootCmd.AddCommand(scanCmd)

	var prepCmd = &cobra.Command{
		Use:   "prep <url|company>",
		Short: "Generate an interview prep document for a job posting",
		Args:  cobra.ExactArgs(1),
		Run:   runPrep,
	}
	prepCmd.Flags().StringVarP(&resumePath, "resume", "r", "resume.template.data-platform.tex", "Path to resume LaTeX file")
	rootCmd.AddCommand(prepCmd)

	var whyCmd = &cobra.Command{
		Use:   "why <company|id>",
		Short: "Generate a 'Why do you want to join X?' answer for a job application",
		Args:  cobra.ExactArgs(1),
		Run:   runWhy,
	}
	whyCmd.Flags().StringVarP(&resumePath, "resume", "r", "resume.template.data-platform.tex", "Path to resume LaTeX file")
	rootCmd.AddCommand(whyCmd)

	var serveCmd = &cobra.Command{
		Use:   "serve",
		Short: "Start HTTP server for remote resume matching",
		Run:   runServe,
	}
	serveCmd.Flags().IntVar(&servePort, "port", 8080, "Port to listen on")
	serveCmd.Flags().StringVar(&serveToken, "token", "", "Bearer token for auth (or API_TOKEN env var)")
	rootCmd.AddCommand(serveCmd)

	var pipelineCmd = &cobra.Command{
		Use:   "pipeline",
		Short: "View your job application pipeline",
		Run:   runPipeline,
	}
	pipelineCmd.Flags().String("by", "", "Group by: industry, role, or both (default)")
	rootCmd.AddCommand(pipelineCmd)

	var statusCmd = &cobra.Command{
		Use:   "status <company|url|id> <status>",
		Short: "Update a job's status (applied, screening, interview, offer, rejected, ghosted, withdrawn)",
		Args:  cobra.ExactArgs(2),
		Run: func(cmd *cobra.Command, args []string) {
			if err := InitDB(); err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			user, err := CurrentUser()
			if err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			query, newStatus := args[0], args[1]
			var id int
			if n, err := strconv.Atoi(query); err == nil {
				id = n
			} else {
				job, err := FindJobByQuery(user.ID, query)
				if err != nil {
					fmt.Fprintf(os.Stderr, "error: %v\n", err)
					os.Exit(1)
				}
				fmt.Printf("Matched: [%d] %s — %s\n", job.ID, job.Company, job.Title)
				id = job.ID
			}
			if err := UpdateJobStatus(user.ID, id, newStatus); err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("→ %s\n", newStatus)
		},
	}
	rootCmd.AddCommand(statusCmd)
	rootCmd.AddCommand(syncCmd)
	rootCmd.AddCommand(ghostCmd)

	var gmailAuthCmd = &cobra.Command{
		Use:   "gmail-auth",
		Short: "Authorize Gmail access and print token for storing in secrets",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			runGmailAuth(args)
		},
	}
	rootCmd.AddCommand(gmailAuthCmd)

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
