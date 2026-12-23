// SPDX-License-Identifier: MIT

package provider

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

type irreversibleNote struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
}

func (note irreversibleNote) String() string { return note.Target + ": " + note.Reason }

// showIrreversible warns of each effect in the preview that the library cannot
// undo. The plan has the preview too, but as one long attribute, and a person
// must see these effects before they approve the plan.
func showIrreversible(preview, resource string, diags *diag.Diagnostics) {
	var shown struct {
		Irreversible []irreversibleNote `json:"irreversible"`
	}
	if preview == "" {
		return
	}
	if err := json.Unmarshal([]byte(preview), &shown); err != nil {
		diags.AddError("Read the BIG-IP preview", err.Error())
		return
	}
	warnIrreversible(shown.Irreversible, resource, diags)
}

func warnIrreversible(notes []irreversibleNote, resource string, diags *diag.Diagnostics) {
	if len(notes) == 0 {
		return
	}
	// Terraform groups warnings with the same summary and hides all but the first.
	diags.AddWarning("This change of "+resource+" cannot be undone", listNotes(notes))
}

func listNotes(notes []irreversibleNote) string {
	lines := make([]string, len(notes))
	for index, note := range notes {
		lines[index] = fmt.Sprintf("- %s", note)
	}
	return strings.Join(lines, "\n")
}
