package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"gokin/internal/chat"
	"gokin/internal/rewind"

	"github.com/spf13/cobra"
)

func newSessionsCmd() *cobra.Command {
	root := &cobra.Command{Use: "sessions", Short: "Inspect and manage saved local conversations", Args: cobra.NoArgs}
	root.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	var directory string
	root.PersistentFlags().StringVar(&directory, "dir", "", "only include sessions from this working directory")

	add := func(use, short string, args cobra.PositionalArgs, run func(*cobra.Command, *chat.HistoryManager, string, []string) error) *cobra.Command {
		command := &cobra.Command{Use: use, Short: short, Args: args}
		command.RunE = func(cmd *cobra.Command, args []string) error {
			dir := directory
			if dir != "" {
				absolute, err := filepath.Abs(dir)
				if err != nil {
					return err
				}
				dir = absolute
			}
			history, err := chat.NewHistoryManager()
			if err != nil {
				return err
			}
			return run(cmd, history, dir, args)
		}
		root.AddCommand(command)
		return command
	}
	listPage := sessionPage{}
	list := add("list", "List saved sessions as JSON", cobra.NoArgs, func(cmd *cobra.Command, history *chat.HistoryManager, dir string, _ []string) error {
		sessions, problems, err := history.ListSessionsWithProblems()
		if err != nil {
			return err
		}
		if err := listPage.validate(); err != nil {
			return err
		}
		for _, problem := range problems {
			fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %v\n", problem)
		}
		matches := make([]chat.SessionInfo, 0, len(sessions))
		for _, session := range sessions {
			if session.MatchesDirectory(dir) {
				matches = append(matches, session)
			}
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(sessionPageOf(matches, listPage))
	})
	listPage.flags(list)
	add("info SESSION_ID", "Read saved session metadata as JSON", cobra.ExactArgs(1), func(cmd *cobra.Command, history *chat.HistoryManager, dir string, args []string) error {
		info, err := history.LoadSessionInfo(args[0])
		if err != nil {
			return err
		}
		if !info.MatchesDirectory(dir) {
			return fmt.Errorf("session %q belongs to a different project", args[0])
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(info)
	})
	add("usage SESSION_ID", "Read saved token usage and estimated costs as JSON", cobra.ExactArgs(1), func(cmd *cobra.Command, history *chat.HistoryManager, dir string, args []string) error {
		report, err := history.LoadSessionUsage(args[0], dir)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
	})
	messagePage := sessionPage{}
	var retained, withIDs, delegated bool
	var agentID string
	messages := add("messages SESSION_ID", "Read saved transcript messages as JSON", cobra.ExactArgs(1), func(cmd *cobra.Command, history *chat.HistoryManager, dir string, args []string) error {
		if err := messagePage.validate(); err != nil {
			return err
		}
		if cmd.Flags().Changed("agent") && agentID == "" {
			return fmt.Errorf("--agent requires a non-empty agent ID")
		}
		state, err := history.LoadFull(args[0])
		if err != nil {
			return err
		}
		if !(chat.SessionInfo{WorkDir: state.WorkDir}).MatchesDirectory(dir) {
			return fmt.Errorf("session %q belongs to a different project", args[0])
		}
		if delegated || agentID != "" {
			if retained {
				return fmt.Errorf("--retained applies to the main session context")
			}
			return writeDelegatedTranscript(cmd, state.ID, agentID, messagePage)
		}
		if retained {
			if withIDs {
				return fmt.Errorf("--with-ids requires the expanded transcript; omit --retained")
			}
			return writeSavedSessionMessages(cmd, state.ID, state.Transcript(), messagePage, false)
		}
		transcript, err := rewind.ExportTranscript(state)
		if err != nil {
			return fmt.Errorf("expand saved transcript: %w", err)
		}
		return writeSavedSessionMessages(cmd, state.ID, transcript, messagePage, withIDs)
	})
	messagePage.flags(messages)
	messages.Flags().BoolVar(&retained, "retained", false, "show the saved context window with summary markers")
	messages.Flags().BoolVar(&withIDs, "with-ids", false, "include stable transcript message UUIDs for branching")
	messages.Flags().BoolVar(&delegated, "delegated", false, "read saved SDK subagent frames")
	messages.Flags().StringVar(&agentID, "agent", "", "read saved frames from one SDK subagent")
	var forkUpTo, forkTitle string
	fork := add("fork SESSION_ID", "Branch a saved transcript into a new session", cobra.ExactArgs(1), func(cmd *cobra.Command, history *chat.HistoryManager, dir string, args []string) error {
		source, err := history.LoadFull(args[0])
		if err != nil {
			return err
		}
		if !(chat.SessionInfo{WorkDir: source.WorkDir}).MatchesDirectory(dir) {
			return fmt.Errorf("session %q belongs to a different project", args[0])
		}
		if cmd.Flags().Changed("up-to") && forkUpTo == "" {
			return fmt.Errorf("--up-to requires a message UUID")
		}
		if cmd.Flags().Changed("title") && forkTitle == "" {
			return fmt.Errorf("--title must be non-empty")
		}
		id, err := forkSavedSession(history, source, forkUpTo, forkTitle)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"sessionId": id})
	})
	fork.Flags().StringVar(&forkUpTo, "up-to", "", "last message UUID to copy (inclusive)")
	fork.Flags().StringVar(&forkTitle, "title", "", "title for the new conversation")
	add("rename SESSION_ID TITLE", "Rename a saved session", cobra.ExactArgs(2), func(_ *cobra.Command, history *chat.HistoryManager, dir string, args []string) error {
		return history.RenameSavedSession(args[0], dir, args[1])
	})
	add("tag SESSION_ID [TAG]", "Set a saved session tag or clear it when omitted", cobra.RangeArgs(1, 2), func(_ *cobra.Command, history *chat.HistoryManager, dir string, args []string) error {
		tag := ""
		if len(args) == 2 {
			tag = args[1]
		}
		return history.TagSavedSession(args[0], dir, tag)
	})
	return root
}

func writeDelegatedTranscript(cmd *cobra.Command, sessionID, agentID string, page sessionPage) error {
	out := cmd.OutOrStdout()
	prefix := "["
	err := chat.WalkDelegatedTranscript(sessionID, agentID, page.offset, page.limit, func(frame json.RawMessage) error {
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "%s%s", prefix, frame)
		prefix = ","
		return err
	})
	if err != nil {
		return err
	}
	if prefix == "[" {
		_, err = fmt.Fprint(out, "[]\n")
	} else {
		_, err = fmt.Fprint(out, "]\n")
	}
	return err
}

type sessionPage struct {
	offset int
	limit  int
}

func (p *sessionPage) flags(cmd *cobra.Command) {
	cmd.Flags().IntVar(&p.offset, "offset", 0, "number of entries to skip")
	cmd.Flags().IntVar(&p.limit, "limit", 0, "maximum number of entries (0 means all)")
}

func (p sessionPage) validate() error {
	if p.offset < 0 || p.limit < 0 {
		return fmt.Errorf("limit and offset must be non-negative")
	}
	return nil
}

func sessionPageOf[T any](items []T, p sessionPage) []T {
	start := min(p.offset, len(items))
	items = items[start:]
	if p.limit != 0 && p.limit < len(items) {
		items = items[:p.limit]
	}
	return items
}
