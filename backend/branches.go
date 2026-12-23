package main

import (
	"context"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// validBranchName applies git's core rules for a branch name, so a bad name is
// refused here as validation. 100 is the forges' own limit on a new branch.
func validBranchName(name string) bool {
	if name == "" || len(name) > 250 || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.HasPrefix(name, "-") || strings.Contains(name, "..") || strings.Contains(name, "//") ||
		strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".") || strings.Contains(name, "@{") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return false
		}
	}
	return true
}

type gtBranch struct {
	Name   string `json:"name"`
	Commit struct {
		ID string `json:"id"`
	} `json:"commit"`
	Protected         bool `json:"protected"`
	RequiredApprovals int  `json:"required_approvals"`
	EnableStatusCheck bool `json:"enable_status_check"`
}

func (s scope) branchInfo(name, sha string) gp.BranchInfo {
	return gp.BranchInfo{Name: name, SHA: sha, URL: s.web("/src/branch/" + filePath(name))}
}

// GetBranch implements gp.BranchManager.
func (p *gtProvider) GetBranch(_ context.Context, req gp.GetBranchRequest) (gp.BranchInfo, error) {
	if !validBranchName(req.Name) {
		return gp.BranchInfo{}, gp.Errorf(gp.CodeValidation, "invalid branch name")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.BranchInfo{}, err
	}
	var b gtBranch
	if err := s.api.get(s.path+"/branches/"+pathPart(req.Name), &b); err != nil {
		return gp.BranchInfo{}, err
	}
	return s.branchInfo(b.Name, b.Commit.ID), nil
}

// CreateBranch implements gp.BranchManager: a new branch at the head of From
// (the default branch when empty). The source is looked up first so a missing one
// is not_found.
func (p *gtProvider) CreateBranch(_ context.Context, req gp.CreateBranchRequest) (gp.BranchInfo, error) {
	if !validBranchName(req.Name) || len(req.Name) > 100 {
		return gp.BranchInfo{}, gp.Errorf(gp.CodeValidation, "invalid branch name (at most 100 characters)")
	}
	from := firstNonEmpty(strings.TrimSpace(req.From), req.Target.Repo.DefaultBranch)
	if from != "" && !validBranchName(from) {
		return gp.BranchInfo{}, gp.Errorf(gp.CodeValidation, "invalid source branch name")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.BranchInfo{}, err
	}
	if from == "" {
		var g gtRepo
		if err := s.api.get(s.path, &g); err != nil {
			return gp.BranchInfo{}, err
		}
		from = g.DefaultBranch
	}
	var src gtBranch
	if err := s.api.get(s.path+"/branches/"+pathPart(from), &src); err != nil {
		return gp.BranchInfo{}, err
	}
	var made gtBranch
	body := map[string]any{"new_branch_name": req.Name, "old_ref_name": src.Commit.ID}
	if err := s.api.send("POST", s.path+"/branches", body, &made); err != nil {
		return gp.BranchInfo{}, err
	}
	return s.branchInfo(req.Name, firstNonEmpty(made.Commit.ID, src.Commit.ID)), nil
}
