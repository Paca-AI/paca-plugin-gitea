package main

import gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"

// Compile-time proof that the provider implements the SPI and exactly the
// optional interfaces Describe declares (the conformance suite checks the
// declarations match).
var (
	_ gp.Provider          = (*gtProvider)(nil)
	_ gp.ThreadResolver    = (*gtProvider)(nil)
	_ gp.FileReader        = (*gtProvider)(nil)
	_ gp.LabelManager      = (*gtProvider)(nil)
	_ gp.ReviewerRequester = (*gtProvider)(nil)
	_ gp.AssigneeSetter    = (*gtProvider)(nil)
	_ gp.Merger            = (*gtProvider)(nil)
	_ gp.CheckRerunner     = (*gtProvider)(nil)
	_ gp.WebhookManager    = (*gtProvider)(nil)
	_ gp.IdentityDeleter   = (*gtProvider)(nil)
	_ gp.BranchManager     = (*gtProvider)(nil)
	_ gp.IdentityDescriber = (*gtProvider)(nil)
	_ gp.IssueLister       = (*gtProvider)(nil)
	_ gp.ReviewLister      = (*gtProvider)(nil)
)
