package main

import (
	"strconv"
	"strings"
)

// prBlock is one entry of a PR list: a PR on its own, or the PRs of one review
// (or of a suggested one) under a heading that says what they are together.
type prBlock struct {
	Rows []prRow
	// Review is the review these PRs are in; Offer the review suggested for them.
	Review *CodeReview
	Offer  *reviewGroupOffer
	// Elsewhere are the review's PRs this list does not show.
	Elsewhere []string
}

func (b prBlock) Grouped() bool { return b.Review != nil || b.Offer != nil }

// Name is what the PRs are together: the review's title, else their first
// PR's.
func (b prBlock) Name() string {
	if b.Review != nil && b.Review.Title != "" {
		return b.Review.Title
	}
	return b.Rows[0].Title
}

// groupBlocks gathers the rows of one review, and of one suggested review, at
// the place of the first of them, which keeps the list's order. placed says
// which offers a list showed, so the page need not offer them again above it.
func groupBlocks(rows []prRow, cr reviewsOnPRs, placed map[string]bool) []prBlock {
	offerOf := map[string]int{}
	for i, o := range cr.Groups {
		for _, p := range o.PRs {
			offerOf[strings.ToLower(p.Ref().String())] = i
		}
	}
	at := map[string]int{}
	var out []prBlock
	for _, r := range rows {
		key := r.key()
		if c, ok := cr.In[key]; ok && len(c.PRs) > 1 {
			g := "r" + strconv.FormatInt(c.ID, 10)
			if i, seen := at[g]; seen {
				r.CanReview = false
				out[i].Rows = append(out[i].Rows, r)
				continue
			}
			review := c
			r.CanReview = false
			at[g] = len(out)
			out = append(out, prBlock{Rows: []prRow{r}, Review: &review})
			continue
		}
		if i, ok := offerOf[key]; ok {
			g := "o" + cr.Groups[i].Refs
			if j, seen := at[g]; seen {
				r.CanReview = false
				out[j].Rows = append(out[j].Rows, r)
				continue
			}
			offer := cr.Groups[i]
			r.CanReview = false
			at[g] = len(out)
			out = append(out, prBlock{Rows: []prRow{r}, Offer: &offer})
			continue
		}
		out = append(out, prBlock{Rows: []prRow{r}})
	}
	for i := range out {
		b := &out[i]
		shown := map[string]bool{}
		for _, r := range b.Rows {
			shown[r.key()] = true
		}
		switch {
		case b.Review != nil:
			for _, p := range b.Review.PRs {
				if !shown[strings.ToLower(p.Ref().String())] {
					b.Elsewhere = append(b.Elsewhere, repoName(p.Repo)+"#"+strconv.Itoa(p.Number))
				}
			}
		case b.Offer != nil && len(b.Rows) == 1:
			// One PR of a suggestion is not a group here; the banner offers it.
			b.Rows[0].CanReview = true
			b.Offer = nil
		case b.Offer != nil:
			placed[b.Offer.Refs] = true
		}
	}
	return out
}
