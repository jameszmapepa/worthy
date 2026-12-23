package metrics

import (
	"context"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/jameszmapepa/worthy/internal/github"
)

var newcomerAssocs = map[string]bool{
	"FIRST_TIME_CONTRIBUTOR": true,
	"NONE":                   true,
	"CONTRIBUTOR":            true,
}

const newcomerWindow = 90 * 24 * time.Hour

const issueSampleCap = 12

func processPulls(prs []github.PullRequest, now time.Time) (merged, unmerged, newcomerMerged, newcomerUnmerged int) {
	windowStart := now.Add(-newcomerWindow)
	for _, pr := range prs {
		if pr.IsMerged() {
			merged++
		} else {
			unmerged++
		}

		if !newcomerAssocs[pr.AuthorAssoc] {
			continue
		}

		if pr.ClosedAt == nil || pr.ClosedAt.Before(windowStart) {
			continue
		}

		if pr.IsMerged() && pr.MergedBy != nil && pr.MergedBy.Login == pr.User.Login {
			continue
		}
		if pr.IsMerged() {
			newcomerMerged++
		} else {
			newcomerUnmerged++
		}
	}
	return merged, unmerged, newcomerMerged, newcomerUnmerged
}

func isBot(u github.User) bool {
	return strings.HasSuffix(u.Login, "[bot]") || u.Type == "Bot"
}

func medianTTFR(
	gctx context.Context,
	c *github.Client,
	owner, repo string,
	sem *semaphore.Weighted,
	issues []github.Issue,
) (median float64, complete bool, err error) {
	sample := commentedIssues(issues)
	hoursByIssue := make([]float64, len(sample))
	unread := make([]bool, len(sample))

	g, ictx := errgroup.WithContext(gctx)
	for i, iss := range sample {
		g.Go(func() error {
			var comments []github.Comment
			fetchErr := withCall(ictx, sem, func() error {
				var e error
				comments, e = c.IssueComments(ictx, owner, repo, iss.Number)
				return e
			})
			if isCancelled(fetchErr) {
				return fetchErr
			}
			unread[i] = isUnread(fetchErr)
			hoursByIssue[i] = firstResponseHours(iss, comments)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return 0, false, err
	}
	return medianOfAnswered(hoursByIssue), !slices.Contains(unread, true), nil
}

func commentedIssues(issues []github.Issue) []github.Issue {
	sample := make([]github.Issue, 0, issueSampleCap)
	for _, iss := range issues {
		if iss.IsPullRequest() || iss.Comments == 0 {
			continue
		}
		if len(sample) >= issueSampleCap {
			break
		}
		sample = append(sample, iss)
	}
	return sample
}

const noResponse = -1

func firstResponseHours(iss github.Issue, comments []github.Comment) float64 {
	for _, cm := range comments {
		if cm.User.Login == iss.User.Login || isBot(cm.User) {
			continue
		}
		if h := cm.CreatedAt.Sub(iss.CreatedAt).Hours(); h >= 0 {
			return h
		}
		return noResponse
	}
	return noResponse
}

func medianOfAnswered(hoursByIssue []float64) float64 {
	hours := make([]float64, 0, len(hoursByIssue))
	for _, h := range hoursByIssue {
		if h >= 0 {
			hours = append(hours, h)
		}
	}
	if len(hours) == 0 {
		return 0
	}
	slices.Sort(hours)
	mid := len(hours) / 2
	if len(hours)%2 == 0 {
		return (hours[mid-1] + hours[mid]) / 2
	}
	return hours[mid]
}

var staleOpenPRNewcomerAssocs = map[string]bool{
	"FIRST_TIME_CONTRIBUTOR": true,
	"FIRST_TIMER":            true,
	"NONE":                   true,
	"CONTRIBUTOR":            true,
}

const staleNewcomerOpenPRDays = 30

func processOpenPulls(prs []github.PullRequest, now time.Time) (openCount int, medianAgeDays float64, staleNewcomerCount int) {
	ages := make([]float64, 0, len(prs))
	for _, pr := range prs {
		if pr.State != "open" {
			continue
		}
		ageDays := now.Sub(pr.CreatedAt).Hours() / 24
		ages = append(ages, ageDays)
		openCount++
		if staleOpenPRNewcomerAssocs[pr.AuthorAssoc] && ageDays > staleNewcomerOpenPRDays {
			staleNewcomerCount++
		}
	}
	if len(ages) == 0 {
		return 0, 0, 0
	}
	slices.Sort(ages)
	mid := len(ages) / 2
	if len(ages)%2 == 0 {
		medianAgeDays = (ages[mid-1] + ages[mid]) / 2
	} else {
		medianAgeDays = ages[mid]
	}
	return openCount, medianAgeDays, staleNewcomerCount
}
