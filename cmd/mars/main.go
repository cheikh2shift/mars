package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mars-mail/mars/internal/auth"
	"github.com/mars-mail/mars/internal/config"
	"github.com/mars-mail/mars/internal/mail"
	"github.com/mars-mail/mars/internal/marc"
	"github.com/mars-mail/mars/internal/openrouter"
	"github.com/mars-mail/mars/internal/store"
	"github.com/mars-mail/mars/internal/tui"
	"github.com/spf13/cobra"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config load error: %v\n", err)
		os.Exit(1)
	}
	st, err := store.Open()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sqlite store error: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()

	var debugMode bool

	root := &cobra.Command{
		Use:   "mars",
		Short: "MARS — Mail Auto Reply Service (TUI & CLI)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return tui.Run(cfg, st, debugMode)
		},
	}
	root.PersistentFlags().BoolVarP(&debugMode, "debug", "d", false, "Enable detailed diagnostic logging for mail fetch, matching, and SMTP (saved to ~/.mars/debug.log)")

	authCmd := &cobra.Command{
		Use:   "auth",
		Short: "Authenticate with OpenRouter via OAuth2 PKCE",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			sess, err := auth.StartOpenRouterPKCE(ctx)
			if err != nil {
				return err
			}
			fmt.Printf("Open this URL to authorize MARS:\n%s\n", sess.AuthURL)
			key, err := sess.WaitAndExchange(ctx)
			if err != nil {
				return err
			}
			cfg.OpenRouterAPIKey = key
			cfg.AuthMethod = "oauth2"
			return config.Save(cfg)
		},
	}

	marcCmd := &cobra.Command{Use: "marc", Short: "Manage Mail Auto Reply Configurations"}
	marcList := &cobra.Command{
		Use:   "list",
		Short: "List MARC files indexed in SQLite",
		RunE: func(cmd *cobra.Command, args []string) error {
			list, err := st.ListMARCs()
			if err != nil {
				return err
			}
			for _, r := range list {
				mode := "all"
				if loaded, readErr := marc.ReadFile(r.FilePath); readErr == nil {
					mode = loaded.EffectiveMatchMode()
				}
				fmt.Printf("%-28s %-8v %-5s %s\n", r.Slug, r.Enabled, mode, strings.Join(r.Keywords, ", "))
			}
			return nil
		},
	}
	marcGen := &cobra.Command{
		Use:   "generate [strategy]",
		Short: "Generate a MARC file from a reply strategy using OpenRouter tools",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client := openrouter.NewClient(cfg.OpenRouterAPIKey)
			proposed, err := client.GenerateMARC(context.Background(), cfg.SelectedModel, args[0])
			if err != nil {
				return err
			}
			fmt.Printf("Proposed MARC: %s\nMatch Mode: %s\nSubject Prefix: %q\nKeywords: %s\nReply:\n%s\n\nConfirm? [y/N]: ",
				proposed.Name, proposed.MatchMode, proposed.ReplySubjectPrefix, strings.Join(proposed.Keywords, ", "), proposed.AutoReplyMessage)
			reader := bufio.NewReader(os.Stdin)
			ans, _ := reader.ReadString('\n')
			if strings.ToLower(strings.TrimSpace(ans)) != "y" {
				fmt.Println("Rejected.")
				return nil
			}
			m := &marc.MARC{
				Name:               proposed.Name,
				Slug:               marc.Slugify(proposed.Name),
				Enabled:            true,
				MatchMode:          proposed.MatchMode,
				Keywords:           proposed.Keywords,
				ExcludeKeywords:    proposed.ExcludeKeywords,
				ReplySubjectPrefix: proposed.ReplySubjectPrefix,
				AutoReplyMessage:   proposed.AutoReplyMessage,
				CooldownHours:      proposed.CooldownHours,
			}
			path, err := marc.WriteFile(m)
			if err != nil {
				return err
			}
			return st.UpsertMARC(m, path)
		},
	}
	marcDelete := &cobra.Command{
		Use:   "delete [slug]",
		Short: "Delete a MARC configuration file and remove it from SQLite",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			slug := args[0]
			list, err := st.ListMARCs()
			if err != nil {
				return err
			}
			for _, r := range list {
				if r.Slug == slug {
					_ = os.Remove(r.FilePath)
					break
				}
			}
			return st.DeleteMARC(slug)
		},
	}
	marcCmd.AddCommand(marcList, marcGen, marcDelete)

	var fullResync bool
	var autoYes bool
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Scan emails and send auto-replies after paginated review (5s interval between messages)",
		RunE: func(cmd *cobra.Command, args []string) error {
			logFn := func(line string) {
				if !debugMode {
					return
				}
				if dir, dirErr := config.MarsHomeDir(); dirErr == nil {
					if f, fErr := os.OpenFile(filepath.Join(dir, "debug.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); fErr == nil {
						_, _ = fmt.Fprintln(f, line)
						_ = f.Close()
					}
				}
			}

			ch := make(chan mail.ProgressEvent, 256)
			done := make(chan struct{})
			go func() {
				defer close(done)
				for ev := range ch {
					if debugMode {
						if ev.LogLine != "" {
							fmt.Println(ev.LogLine)
						} else if ev.Stage != "" {
							fmt.Printf("[%3.0f%%] UID:%d %s\n", ev.Percent, ev.LastUID, ev.Stage)
						}
					} else {
						fmt.Printf("\r[%3.0f%%] UID:%d %s", ev.Percent, ev.LastUID, ev.Stage)
					}
				}
				if !debugMode {
					fmt.Println()
				}
			}()
			maxFetch := mail.DefaultFetchNewLimit
			if fullResync {
				maxFetch = 0
			}
			res, err := mail.ScanSyncWithOptions(context.Background(), cfg, st, ch, mail.SyncOptions{
				Debug:      debugMode,
				FullResync: fullResync,
				MaxFetch:   maxFetch,
				LogFunc:    logFn,
			})
			close(ch)
			<-done
			if err != nil {
				return err
			}
			if len(res.PendingReplies) == 0 {
				fmt.Println("No matching messages to reply to.")
				return nil
			}

			if !autoYes {
				const perPage = 5
				totalPages := (len(res.PendingReplies) + perPage - 1) / perPage
				page := 0
				reader := bufio.NewReader(os.Stdin)
				for {
					start := page * perPage
					end := start + perPage
					if end > len(res.PendingReplies) {
						end = len(res.PendingReplies)
					}
					fmt.Printf("\n--- Matched Messages (Page %d/%d · %d total) ---\n", page+1, totalPages, len(res.PendingReplies))
					for i := start; i < end; i++ {
						it := res.PendingReplies[i]
						fmt.Printf("%d. [%s] From: %s\n   Subject: %s\n", i+1, it.Rule.Slug, it.Message.From, it.Message.Subject)
					}
					fmt.Print("\nPress [Enter] to start sending (5s between messages), [n] next page, [p] prev page, [q] cancel: ")
					line, _ := reader.ReadString('\n')
					choice := strings.ToLower(strings.TrimSpace(line))
					if choice == "" {
						break
					}
					if choice == "n" && page < totalPages-1 {
						page++
					} else if choice == "p" && page > 0 {
						page--
					} else if choice == "q" {
						fmt.Println("Cancelled.")
						return nil
					}
				}
			}

			sendCh := make(chan mail.ProgressEvent, 256)
			sendDone := make(chan struct{})
			go func() {
				defer close(sendDone)
				for ev := range sendCh {
					if debugMode && ev.LogLine != "" {
						fmt.Println(ev.LogLine)
					} else if ev.Stage != "" {
						fmt.Printf("[%3.0f%%] %s\n", ev.Percent, ev.Stage)
					}
				}
			}()
			sendErr := mail.SendPendingReplies(context.Background(), cfg.SMTP, st, res.PendingReplies, res.CursorUpdates, sendCh, mail.SendOptions{
				Debug:   debugMode,
				Delay:   mail.DefaultReplyDelay,
				LogFunc: logFn,
			})
			close(sendCh)
			<-sendDone
			return sendErr
		},
	}
	syncCmd.Flags().BoolVar(&fullResync, "full", false, "Fetch and evaluate all messages from UID 0 (cooldown still prevents duplicate replies)")
	syncCmd.Flags().BoolVarP(&autoYes, "yes", "y", false, "Skip interactive review prompt and send immediately with 5s delay")

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show active model, mail servers, and per-MARC cursors",
		RunE: func(cmd *cobra.Command, args []string) error {
			marcs, _ := st.ListMARCs()
			replies, _ := st.CountReplies()
			massSent, _ := st.CountMassEmails()
			fmt.Printf("Model       : %s\n", cfg.SelectedModel)
			fmt.Printf("Incoming    : %s %s:%d (%s)\n", strings.ToUpper(string(cfg.Incoming.Protocol)), cfg.Incoming.Host, cfg.Incoming.Port, cfg.Incoming.Mailbox)
			fmt.Printf("SMTP        : %s:%d\n", cfg.SMTP.Host, cfg.SMTP.Port)
			fmt.Printf("MARC Rules  : %d indexed in SQLite\n", len(marcs))
			for _, m := range marcs {
				cur, _ := st.GetCursor(m.Slug, string(cfg.Incoming.Protocol), cfg.Incoming.Host, cfg.Incoming.Mailbox)
				fmt.Printf("  - %-22s : Last UID #%d (enabled=%v)\n", m.Slug, cur.LastUID, m.Enabled)
			}
			fmt.Printf("Replies Sent: %d total\n", replies)
			fmt.Printf("Mass Sent   : %d total\n", massSent)
			return nil
		},
	}

	root.AddCommand(authCmd, marcCmd, syncCmd, statusCmd)
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}
