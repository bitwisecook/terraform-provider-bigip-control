// SPDX-License-Identifier: MIT

package provider

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// previewNote is an effect or a warning in a preview.
type previewNote struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
}

func (note previewNote) String() string { return note.Target + ": " + note.Reason }

// showPreview warns of each effect in the preview that the library cannot undo,
// and passes on the warnings of the library. The plan has the preview too, but as one long attribute, and a person
// must see these effects before they approve the plan.
func showPreview(preview, resource string, diags *diag.Diagnostics) {
	var shown struct {
		Irreversible []previewNote `json:"irreversible"`
		Warnings     []previewNote `json:"warnings"`
	}
	if preview == "" {
		return
	}
	if err := json.Unmarshal([]byte(preview), &shown); err != nil {
		diags.AddError("Read the BIG-IP preview", err.Error())
		return
	}
	warnIrreversible(shown.Irreversible, resource, diags)
	warnUnchecked(shown.Warnings, resource, diags)
}

// warnUnchecked gives what the library cannot check and a person should.
func warnUnchecked(notes []previewNote, resource string, diags *diag.Diagnostics) {
	if len(notes) != 0 {
		diags.AddWarning("Check this change of "+resource, listNotes(notes))
	}
}

func warnIrreversible(notes []previewNote, resource string, diags *diag.Diagnostics) {
	if len(notes) == 0 {
		return
	}
	// Terraform groups warnings with the same summary and hides all but the first.
	diags.AddWarning("This change of "+resource+" cannot be undone", listNotes(notes))
}

func listNotes(notes []previewNote) string {
	lines := make([]string, len(notes))
	for index, note := range notes {
		lines[index] = fmt.Sprintf("- %s", note)
	}
	return strings.Join(lines, "\n")
}
