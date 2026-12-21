package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

const maxNodeAccounts = 1000

type company struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type branch struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Accounts int    `json:"accounts"`
}

type plan struct {
	Company      company  `json:"company"`
	AccountLimit int      `json:"account_limit"`
	BranchLimit  int      `json:"branch_limit"`
	Branches     []branch `json:"branches"`
	Modules      []string `json:"modules"`
}

// The node receives only its own allocation. Other branches' settings never
// come from an API request or the mutable PBX configuration.
type allocation struct {
	Company      company `json:"company"`
	Branch       branch  `json:"branch"`
	AccountLimit int     `json:"account_limit"`
	BranchLimit  int     `json:"branch_limit"`
	BranchCount  int     `json:"branch_count"`
	Register     bool    `json:"register"`
	Calls        bool    `json:"calls"`
}

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func validName(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= 256
}

func readPlan(path, companyID, branchID string) (*allocation, error) {
	if path == "" && companyID == "" && branchID == "" {
		return nil, nil // standalone development node
	}
	if path == "" || !idPattern.MatchString(companyID) || !idPattern.MatchString(branchID) {
		return nil, errors.New("specify -plan, -company-id and -branch-id together")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p plan
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("invalid plan: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing data in plan")
	}
	if p.Company.ID != companyID || !validName(p.Company.Name) {
		return nil, errors.New("unknown or invalid company")
	}
	if p.BranchLimit < 1 || len(p.Branches) > p.BranchLimit || p.AccountLimit < 0 || p.Modules == nil {
		return nil, errors.New("invalid plan limits or missing modules")
	}
	a := &allocation{Company: p.Company, BranchLimit: p.BranchLimit, BranchCount: len(p.Branches), AccountLimit: p.AccountLimit}
	remaining := p.AccountLimit
	seen := make(map[string]bool)
	for _, b := range p.Branches {
		if !idPattern.MatchString(b.ID) || !validName(b.Name) || seen[b.ID] {
			return nil, errors.New("invalid or duplicate branch")
		}
		seen[b.ID] = true
		if b.Accounts < 0 || b.Accounts > maxNodeAccounts || b.Accounts > remaining {
			return nil, fmt.Errorf("invalid account allocation for branch %s", b.ID)
		}
		remaining -= b.Accounts
		if b.ID == branchID {
			a.Branch = b
		}
	}
	if a.Branch.ID == "" {
		return nil, errors.New("branch not listed in company plan")
	}
	for _, module := range p.Modules {
		switch module {
		case "register":
			a.Register = true
		case "calls":
			a.Calls = true
		default:
			return nil, fmt.Errorf("unknown module %q", module)
		}
	}
	if a.Calls && !a.Register {
		return nil, errors.New("calls require register")
	}
	return a, nil
}

// On first use migrate an existing standalone volume without changing its
// domain, accounts or Digest realm. A bound volume cannot fall back to standalone.
func (c *control) bind(a *allocation) error {
	if c.CompanyID != "" || c.BranchID != "" {
		if a == nil || c.CompanyID != a.Company.ID || c.BranchID != a.Branch.ID {
			return errors.New("configuration belongs to a different company or branch")
		}
	} else if a != nil {
		c.CompanyID, c.BranchID = a.Company.ID, a.Branch.ID
		if err := c.persist(c.Domain, c.Realm, c.Accounts, c.Access); err != nil {
			c.CompanyID, c.BranchID = "", ""
			return err
		}
	}
	c.allocation = a
	return nil
}

func (c *control) accountLimit() int {
	if c.allocation == nil {
		return maxNodeAccounts
	}
	return c.allocation.Branch.Accounts
}

func (c *control) registrationEnabled() bool {
	return c.allocation == nil || c.allocation.Register
}

func (c *control) callsEnabled() bool {
	return c.allocation == nil || c.allocation.Calls
}
