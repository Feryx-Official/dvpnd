// SPDX-License-Identifier: Apache-2.0

package context

import (
	"bytes"
	"testing"
	"time"

	sessiontypes "github.com/Feryx-Official/feryxhub/v12/x/session/types/v3"

	"github.com/Feryx-Official/dvpnd/v9/lite"
	"github.com/Feryx-Official/dvpnd/v9/types"
)

// TestAUsageReportIsTheNodesOwn: the node reports its sessions with one
// message for each, in their order, as the messages of one transaction, and
// none carries a proof signature. Each names the node as its sender, its
// session and that session's figures.
//
// Rules: [CH-15].
func TestAUsageReportIsTheNodesOwn(t *testing.T) {
	signer := bytes.Repeat([]byte{7}, 20)
	config := types.NewConfig().WithDefaultValues()
	config.Node.RemoteURL = "https://127.0.0.1:8585"
	c := NewContext().WithConfig(config).WithClient(lite.NewDefaultClient().WithFromAddress(signer))
	reports := []types.Report{
		{ID: 3, Download: 5, Upload: 7, Duration: time.Minute},
		{ID: 9, Download: 11, Upload: 13, Duration: 2 * time.Minute},
		{ID: 4, Download: 0, Upload: 0, Duration: 0},
	}

	messages := c.sessionReportMsgs(reports...)
	if len(messages) != len(reports) {
		t.Fatalf("%d sessions are reported with %d messages", len(reports), len(messages))
	}
	for i, m := range messages {
		got, ok := m.(*sessiontypes.MsgUpdateSessionRequest)
		if !ok {
			t.Fatalf("message %d is a %T", i, m)
		}
		want := reports[i]
		if got.ID != want.ID || got.DownloadBytes.Int64() != want.Download || got.UploadBytes.Int64() != want.Upload || got.Duration != want.Duration {
			t.Errorf("message %d reports session %d with %s down, %s up and %s; want session %d with %d, %d and %s",
				i, got.ID, got.DownloadBytes, got.UploadBytes, got.Duration, want.ID, want.Download, want.Upload, want.Duration)
		}
		if got.From != c.Address().String() {
			t.Errorf("message %d is from %s, want the node's address %s", i, got.From, c.Address())
		}
		if len(got.Signature) != 0 {
			t.Errorf("message %d carries a proof signature of %d bytes; a report is the node's own and carries none", i, len(got.Signature))
		}
	}
	if messages := c.sessionReportMsgs(); len(messages) != 0 {
		t.Errorf("no session is reported with %d messages", len(messages))
	}
}
