package main

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"gokin/internal/gitexec"
)

type worktreeReview struct {
	number string
	kind   string
}

var reviewNumber = regexp.MustCompile(`^[0-9]{1,20}$`)
var pullReviewPath = regexp.MustCompile(`^/[^/]+/[^/]+/pull/([0-9]+)/?$`)
var mergeReviewPath = regexp.MustCompile(`^/(?:[^/]+/){2,}-/merge_requests/([0-9]+)/?$`)

func parseWorktreeReview(value string) (worktreeReview, error) {
	if number, ok := strings.CutPrefix(value, "#"); ok {
		if number = strings.TrimLeft(number, "0"); reviewNumber.MatchString(number) {
			return worktreeReview{number: number}, nil
		}
		return worktreeReview{}, fmt.Errorf("expected a positive PR/MR number after #")
	}
	if !strings.Contains(value, "://") {
		return worktreeReview{}, nil
	}
	link, err := url.Parse(value)
	if err != nil || (link.Scheme != "https" && link.Scheme != "http") || link.Hostname() == "" || link.User != nil {
		return worktreeReview{}, fmt.Errorf("expected a GitHub pull request or GitLab merge request URL")
	}
	for _, candidate := range []struct {
		pattern *regexp.Regexp
		kind    string
	}{{pullReviewPath, "pull"}, {mergeReviewPath, "merge-requests"}} {
		if match := candidate.pattern.FindStringSubmatch(link.Path); match != nil {
			if number := strings.TrimLeft(match[1], "0"); reviewNumber.MatchString(number) {
				return worktreeReview{number: number, kind: candidate.kind}, nil
			}
		}
	}
	return worktreeReview{}, fmt.Errorf("expected a GitHub pull request or GitLab merge request URL")
}

func fetchWorktreeReview(ctx context.Context, top, common string, review worktreeReview) (string, error) {
	origin, err := gitexec.WorktreeOriginURL(ctx, top)
	if err != nil {
		return "", fmt.Errorf("worktree PR/MR #%s requires a configured Git origin", review.number)
	}
	kind := review.kind
	standardHost := true
	switch worktreeOriginHost(origin) {
	case "github.com":
		kind = "pull"
	case "gitlab.com":
		kind = "merge-requests"
	default:
		standardHost = false
	}
	transport, err := gitexec.OpenWorktreeOrigin(ctx, top, common)
	if err != nil {
		return "", err
	}
	defer transport.Close()
	pull := "refs/pull/" + review.number + "/head"
	merge := "refs/merge-requests/" + review.number + "/head"
	ref := pull
	if kind == "merge-requests" {
		ref = merge
	}
	if !standardHost {
		refs, err := transport.Run("ls-remote", "--refs", "--", origin, pull, merge)
		if err != nil {
			return "", fmt.Errorf("inspect origin for PR/MR #%s: %w", review.number, err)
		}
		var pullID, mergeID string
		for line := range strings.SplitSeq(refs, "\n") {
			id, foundRef, ok := strings.Cut(line, "\t")
			if ok && foundRef == pull {
				pullID = id
			} else if ok && foundRef == merge {
				mergeID = id
			}
		}
		if pullID != "" && mergeID != "" && pullID != mergeID {
			return "", fmt.Errorf("cannot use PR/MR #%s: origin has both %s and %s at different commits", review.number, pull, merge)
		}
		if kind == "" && pullID == "" && mergeID != "" {
			ref = merge
		}
	}
	commit, err := transport.Fetch(origin, ref)
	if err != nil {
		return "", fmt.Errorf("failed to fetch PR/MR #%s (%s) from origin: %w", review.number, ref, err)
	}
	return commit, nil
}

func worktreeOriginHost(origin string) string {
	if strings.Contains(origin, "://") {
		if remote, err := url.Parse(origin); err == nil {
			return strings.ToLower(remote.Hostname())
		}
		return ""
	}
	if filepath.IsAbs(origin) {
		return ""
	}
	host, _, ok := strings.Cut(origin, ":")
	if !ok {
		return ""
	}
	if _, address, ok := strings.Cut(host, "@"); ok {
		host = address
	}
	return strings.ToLower(host)
}
