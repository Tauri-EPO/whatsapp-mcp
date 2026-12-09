package main

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func sampleButtonsMessage() *waE2E.ButtonsMessage {
	return &waE2E.ButtonsMessage{
		ContentText: proto.String("Choose an appointment type:"),
		Buttons: []*waE2E.ButtonsMessage_Button{
			{
				ButtonID:   proto.String("btn-consult"),
				ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("Consultation")},
				Type:       waE2E.ButtonsMessage_Button_RESPONSE.Enum(),
			},
			{
				ButtonID:   proto.String("btn-exam"),
				ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("Lab Exam")},
				Type:       waE2E.ButtonsMessage_Button_RESPONSE.Enum(),
			},
		},
	}
}

func sampleListMessage() *waE2E.ListMessage {
	return &waE2E.ListMessage{
		Title:       proto.String("Locations"),
		Description: proto.String("Choose a clinic"),
		Sections: []*waE2E.ListMessage_Section{
			{
				Title: proto.String("Zone 1"),
				Rows: []*waE2E.ListMessage_Row{
					{RowID: proto.String("row-central"), Title: proto.String("Central"), Description: proto.String("Open 08:00-18:00")},
				},
			},
			{
				Title: proto.String("Zone 2"),
				Rows: []*waE2E.ListMessage_Row{
					{RowID: proto.String("row-north"), Title: proto.String("North")},
				},
			},
		},
	}
}

func sampleInteractiveMessage() *waE2E.InteractiveMessage {
	return &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String("How can we help?")},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
					{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(`{"display_text":"Yes","id":"qr-yes"}`)},
					{Name: proto.String("cta_url"), ButtonParamsJSON: proto.String(`{"display_text":"Visit","url":"https://example.com"}`)},
					{Name: proto.String("cta_call"), ButtonParamsJSON: proto.String(`{"display_text":"Call","phone_number":"+15551234567"}`)},
					{Name: proto.String("galaxy_message"), ButtonParamsJSON: proto.String(`{"flow_cta":"Schedule","flow_id":"123","flow_token":"secret-flow-token"}`)},
					{Name: proto.String("cta_copy"), ButtonParamsJSON: proto.String(`{"display_text":"Copy code","copy_code":"ABC123"}`)},
				},
			},
		},
	}
}

func sampleHydratedTemplate() *waE2E.TemplateMessage_HydratedFourRowTemplate {
	return &waE2E.TemplateMessage_HydratedFourRowTemplate{
		HydratedContentText: proto.String("Confirm booking?"),
		HydratedButtons: []*waE2E.HydratedTemplateButton{
			{
				Index: proto.Uint32(0),
				HydratedButton: &waE2E.HydratedTemplateButton_QuickReplyButton{
					QuickReplyButton: &waE2E.HydratedTemplateButton_HydratedQuickReplyButton{
						DisplayText: proto.String("Confirm"),
						ID:          proto.String("tpl-yes"),
					},
				},
			},
			{
				Index: proto.Uint32(1),
				HydratedButton: &waE2E.HydratedTemplateButton_UrlButton{
					UrlButton: &waE2E.HydratedTemplateButton_HydratedURLButton{
						DisplayText: proto.String("Details"),
						URL:         proto.String("https://example.com/c"),
					},
				},
			},
			{
				Index: proto.Uint32(2),
				HydratedButton: &waE2E.HydratedTemplateButton_CallButton{
					CallButton: &waE2E.HydratedTemplateButton_HydratedCallButton{
						DisplayText: proto.String("Support"),
						PhoneNumber: proto.String("+5511999990000"),
					},
				},
			},
		},
	}
}

func TestExtractTextContent_InteractiveOptions(t *testing.T) {
	cases := []struct {
		name string
		msg  *waE2E.Message
		want string
	}{
		{
			name: "ButtonsMessage appends its buttons",
			msg:  &waE2E.Message{ButtonsMessage: sampleButtonsMessage()},
			want: "Choose an appointment type:\n[Options: 1) Consultation (id=btn-consult) | 2) Lab Exam (id=btn-exam)]",
		},
		{
			name: "ButtonsMessage without body still surfaces options",
			msg: &waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{Buttons: []*waE2E.ButtonsMessage_Button{
				{ButtonID: proto.String("b1"), ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("Ok")}},
			}}},
			want: "[Options: 1) Ok (id=b1)]",
		},
		{
			name: "ListMessage appends rows from every section",
			msg:  &waE2E.Message{ListMessage: sampleListMessage()},
			want: "Choose a clinic\n[Options: 1) Central — Open 08:00-18:00 (id=row-central) | 2) North (id=row-north)]",
		},
		{
			name: "ListMessage with title only falls back to title",
			msg: &waE2E.Message{ListMessage: &waE2E.ListMessage{
				Title: proto.String("Pick slot"),
				Sections: []*waE2E.ListMessage_Section{
					{Rows: []*waE2E.ListMessage_Row{{RowID: proto.String("s1"), Title: proto.String("09:00")}}},
				},
			}},
			want: "Pick slot\n[Options: 1) 09:00 (id=s1)]",
		},
		{
			name: "InteractiveMessage appends native flow buttons",
			msg:  &waE2E.Message{InteractiveMessage: sampleInteractiveMessage()},
			want: "How can we help?\n[Options: 1) Yes (id=qr-yes) | 2) Visit (link: https://example.com) | 3) Call (call: +15551234567) | 4) Schedule (form, cannot be answered) | 5) Copy code (cta_copy, cannot be answered)]",
		},
		{
			name: "TemplateMessage HydratedTemplate appends buttons",
			msg:  &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{HydratedTemplate: sampleHydratedTemplate()}},
			want: "Confirm booking?\n[Options: 1) Confirm (id=tpl-yes) | 2) Details (link: https://example.com/c) | 3) Support (call: +5511999990000)]",
		},
		{
			name: "TemplateMessage HydratedFourRowTemplate appends buttons",
			msg: &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
				Format: &waE2E.TemplateMessage_HydratedFourRowTemplate_{HydratedFourRowTemplate: sampleHydratedTemplate()},
			}},
			want: "Confirm booking?\n[Options: 1) Confirm (id=tpl-yes) | 2) Details (link: https://example.com/c) | 3) Support (call: +5511999990000)]",
		},
		{
			name: "TemplateMessage legacy FourRowTemplate HydratedHsm appends buttons",
			msg: &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
				Format: &waE2E.TemplateMessage_FourRowTemplate_{FourRowTemplate: &waE2E.TemplateMessage_FourRowTemplate{
					Content: &waE2E.HighlyStructuredMessage{
						HydratedHsm: &waE2E.TemplateMessage{HydratedTemplate: sampleHydratedTemplate()},
					},
				}},
			}},
			want: "Confirm booking?\n[Options: 1) Confirm (id=tpl-yes) | 2) Details (link: https://example.com/c) | 3) Support (call: +5511999990000)]",
		},
		{
			name: "TemplateMessage InteractiveMessageTemplate appends native flow buttons",
			msg: &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
				Format: &waE2E.TemplateMessage_InteractiveMessageTemplate{InteractiveMessageTemplate: sampleInteractiveMessage()},
			}},
			want: "How can we help?\n[Options: 1) Yes (id=qr-yes) | 2) Visit (link: https://example.com) | 3) Call (call: +15551234567) | 4) Schedule (form, cannot be answered) | 5) Copy code (cta_copy, cannot be answered)]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractTextContent(tc.msg); got != tc.want {
				t.Fatalf("extractTextContent() =\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}

	// Quoting an interactive message surfaces its options in quotedContent.
	reply := &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("I want Consultation"),
			ContextInfo: &waE2E.ContextInfo{
				StanzaID:      proto.String("BTN1"),
				Participant:   proto.String("5511888888888@s.whatsapp.net"),
				QuotedMessage: &waE2E.Message{ButtonsMessage: sampleButtonsMessage()},
			},
		},
	}
	ex := extractMessage(reply, time.Now(), "REPLY1")
	if !strings.Contains(ex.quotedContent, "[Options: 1) Consultation (id=btn-consult) | 2) Lab Exam (id=btn-exam)]") {
		t.Fatalf("quotedContent = %q", ex.quotedContent)
	}
	if ex.interactiveOptions != nil {
		t.Fatalf("reply itself should have nil interactiveOptions, got %+v", ex.interactiveOptions)
	}
}

func TestExtractInteractiveOptions_AllTypesAndEnvelopes(t *testing.T) {
	u0, u1, u2 := uint32(0), uint32(1), uint32(2)
	cases := []struct {
		name     string
		msg      *waE2E.Message
		wantType string
		want     []interactiveOption
	}{
		{
			name:     "buttons",
			msg:      &waE2E.Message{ButtonsMessage: sampleButtonsMessage()},
			wantType: interactiveTypeButtons,
			want: []interactiveOption{
				{Kind: optionKindButton, ID: "btn-consult", Label: "Consultation"},
				{Kind: optionKindButton, ID: "btn-exam", Label: "Lab Exam"},
			},
		},
		{
			name: "buttons with NativeFlowInfo",
			msg: &waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{Buttons: []*waE2E.ButtonsMessage_Button{
				{
					ButtonText:     &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("Fill form")},
					Type:           waE2E.ButtonsMessage_Button_NATIVE_FLOW.Enum(),
					NativeFlowInfo: &waE2E.ButtonsMessage_Button_NativeFlowInfo{Name: proto.String("galaxy_message"), ParamsJSON: proto.String(`{"flow_cta":"Open"}`)},
				},
				{
					NativeFlowInfo: &waE2E.ButtonsMessage_Button_NativeFlowInfo{Name: proto.String("cta_url"), ParamsJSON: proto.String(`{"display_text":"Portal","merchant_url":"https://example.com/portal"}`)},
				},
				{
					ButtonID:       proto.String("fallback-id"),
					NativeFlowInfo: &waE2E.ButtonsMessage_Button_NativeFlowInfo{Name: proto.String("quick_reply"), ParamsJSON: proto.String(`{"display_text":"Continue"}`)},
				},
				{
					ButtonID:       proto.String("id-only-nf"),
					Type:           waE2E.ButtonsMessage_Button_NATIVE_FLOW.Enum(),
					NativeFlowInfo: &waE2E.ButtonsMessage_Button_NativeFlowInfo{Name: proto.String("quick_reply"), ParamsJSON: proto.String(`{}`)},
				},
			}}},
			wantType: interactiveTypeButtons,
			want: []interactiveOption{
				{Kind: optionKindForm, Label: "Fill form"},
				{Kind: optionKindURL, Label: "Portal", Target: "https://example.com/portal"},
				{Kind: optionKindQuickReply, ID: "fallback-id", Label: "Continue"},
				{Kind: optionKindQuickReply, ID: "id-only-nf", Label: ""},
			},
		},
		{
			name: "interactive native flow single_select expands sections and falls back when empty",
			msg: &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
				Body: &waE2E.InteractiveMessage_Body{Text: proto.String("Select an option")},
				InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
					NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
						Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
							{
								Name: proto.String("single_select"),
								ButtonParamsJSON: proto.String(`{"title":"Menu","sections":[` +
									`{"title":"Zone 1","rows":[{"id":"row-a","title":"Alpha","description":"First\nchoice"}]},` +
									`{"title":"Zone 2","rows":[{"id":"row-b","title":"Beta"}]}]}`),
							},
							{
								Name:             proto.String("single_select"),
								ButtonParamsJSON: proto.String(`{"title":"Empty menu","sections":[]}`),
							},
						},
					},
				},
			}},
			wantType: interactiveTypeInteractive,
			want: []interactiveOption{
				{Kind: optionKindListRow, Section: "Zone 1", ID: "row-a", Label: "Alpha", Description: "First choice"},
				{Kind: optionKindListRow, Section: "Zone 2", ID: "row-b", Label: "Beta"},
				{Kind: optionKindNativeFlow, Label: "Empty menu", Target: "single_select"},
			},
		},
		{
			name: "interactive carousel cards without body",
			msg: &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
				InteractiveMessage: &waE2E.InteractiveMessage_CarouselMessage_{
					CarouselMessage: &waE2E.InteractiveMessage_CarouselMessage{
						Cards: []*waE2E.InteractiveMessage{
							{InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
								NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
									Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
										{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(`{"display_text":"Card 1","id":"card-1"}`)},
									},
								},
							}},
							{InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
								NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
									Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
										{Name: proto.String("cta_url"), ButtonParamsJSON: proto.String(`{"display_text":"Buy","url":"https://example.com/item2"}`)},
									},
								},
							}},
						},
					},
				},
			}},
			wantType: interactiveTypeInteractive,
			want: []interactiveOption{
				{Kind: optionKindQuickReply, ID: "card-1", Label: "Card 1"},
				{Kind: optionKindURL, Label: "Buy", Target: "https://example.com/item2"},
			},
		},
		{
			name: "template interactive message template with carousel cards",
			msg: &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
				Format: &waE2E.TemplateMessage_InteractiveMessageTemplate{
					InteractiveMessageTemplate: &waE2E.InteractiveMessage{
						InteractiveMessage: &waE2E.InteractiveMessage_CarouselMessage_{
							CarouselMessage: &waE2E.InteractiveMessage_CarouselMessage{
								Cards: []*waE2E.InteractiveMessage{
									{InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
										NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
											Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
												{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(`{"display_text":"Offer 1","id":"offer-1"}`)},
											},
										},
									}},
								},
							},
						},
					},
				},
			}},
			wantType: interactiveTypeTemplate,
			want:     []interactiveOption{{Kind: optionKindQuickReply, ID: "offer-1", Label: "Offer 1"}},
		},
		{
			name:     "list rows across sections",
			msg:      &waE2E.Message{ListMessage: sampleListMessage()},
			wantType: interactiveTypeList,
			want: []interactiveOption{
				{Kind: optionKindListRow, Section: "Zone 1", ID: "row-central", Label: "Central", Description: "Open 08:00-18:00"},
				{Kind: optionKindListRow, Section: "Zone 2", ID: "row-north", Label: "North"},
			},
		},
		{
			name:     "interactive native flow",
			msg:      &waE2E.Message{InteractiveMessage: sampleInteractiveMessage()},
			wantType: interactiveTypeInteractive,
			want: []interactiveOption{
				{Kind: optionKindQuickReply, ID: "qr-yes", Label: "Yes"},
				{Kind: optionKindURL, Label: "Visit", Target: "https://example.com"},
				{Kind: optionKindCall, Label: "Call", Target: "+15551234567"},
				{Kind: optionKindForm, Label: "Schedule"},
				{Kind: optionKindNativeFlow, Label: "Copy code", Target: "cta_copy"},
			},
		},
		{
			name:     "template hydrated buttons",
			msg:      &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{HydratedTemplate: sampleHydratedTemplate()}},
			wantType: interactiveTypeTemplate,
			want: []interactiveOption{
				{Kind: optionKindQuickReply, ID: "tpl-yes", Label: "Confirm", Index: &u0},
				{Kind: optionKindURL, Label: "Details", Target: "https://example.com/c", Index: &u1},
				{Kind: optionKindCall, Label: "Support", Target: "+5511999990000", Index: &u2},
			},
		},
		{
			name: "template interactive message template",
			msg: &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
				Format: &waE2E.TemplateMessage_InteractiveMessageTemplate{InteractiveMessageTemplate: &waE2E.InteractiveMessage{
					Body: &waE2E.InteractiveMessage_Body{Text: proto.String("Rate visit")},
					InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
						NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
							Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
								{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(`{"display_text":"Great","id":"rate-5"}`)},
							},
						},
					},
				}},
			}},
			wantType: interactiveTypeTemplate,
			want:     []interactiveOption{{Kind: optionKindQuickReply, ID: "rate-5", Label: "Great"}},
		},
		{
			name: "wrapped in ephemeral envelope",
			msg: &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{
				Message: &waE2E.Message{ListMessage: sampleListMessage()},
			}},
			wantType: interactiveTypeList,
			want: []interactiveOption{
				{Kind: optionKindListRow, Section: "Zone 1", ID: "row-central", Label: "Central", Description: "Open 08:00-18:00"},
				{Kind: optionKindListRow, Section: "Zone 2", ID: "row-north", Label: "North"},
			},
		},
		{
			name: "wrapped in device-sent and ephemeral envelopes",
			msg: &waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{
				Message: &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{
					Message: &waE2E.Message{ButtonsMessage: sampleButtonsMessage()},
				}},
			}},
			wantType: interactiveTypeButtons,
			want: []interactiveOption{
				{Kind: optionKindButton, ID: "btn-consult", Label: "Consultation"},
				{Kind: optionKindButton, ID: "btn-exam", Label: "Lab Exam"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractInteractiveOptions(tc.msg)
			if got == nil {
				t.Fatal("expected interactive options, got nil")
			}
			if got.MessageType != tc.wantType || !reflect.DeepEqual(got.Options, tc.want) {
				t.Fatalf("got type=%q options=%+v\nwant type=%q options=%+v", got.MessageType, got.Options, tc.wantType, tc.want)
			}
			// Verify extractMessage unwraps and stores the same options and JSON omits secrets/blobs.
			ex := extractMessage(tc.msg, time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), "OPT1")
			if ex.interactiveOptions == nil || ex.interactiveOptions.MessageType != tc.wantType || !reflect.DeepEqual(ex.interactiveOptions.Options, tc.want) {
				t.Fatalf("extractMessage interactiveOptions = %+v, want %+v", ex.interactiveOptions, tc.want)
			}
			encoded, ok := ex.interactiveOptions.column().(string)
			if !ok || encoded == "" {
				t.Fatalf("column() = %v", ex.interactiveOptions.column())
			}
			if strings.Contains(encoded, "secret-flow-token") || strings.Contains(encoded, `"original"`) {
				t.Fatalf("stored JSON leaked raw/opaque payload: %s", encoded)
			}
		})
	}
}

func TestExtractInteractiveOptions_NoOptions(t *testing.T) {
	for name, msg := range map[string]*waE2E.Message{
		"nil":                 nil,
		"plain text":          {Conversation: proto.String("hello")},
		"extended text":       {ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("hello")}},
		"image":               {ImageMessage: &waE2E.ImageMessage{Caption: proto.String("photo")}},
		"buttons without any": {ButtonsMessage: &waE2E.ButtonsMessage{ContentText: proto.String("body")}},
		"list without rows":   {ListMessage: &waE2E.ListMessage{Description: proto.String("body")}},
		"interactive no flow": {InteractiveMessage: &waE2E.InteractiveMessage{Body: &waE2E.InteractiveMessage_Body{Text: proto.String("body")}}},
		"template no buttons": {TemplateMessage: &waE2E.TemplateMessage{HydratedTemplate: &waE2E.TemplateMessage_HydratedFourRowTemplate{HydratedContentText: proto.String("body")}}},
	} {
		if got := extractInteractiveOptions(msg); got != nil {
			t.Errorf("%s: expected nil, got %+v", name, got)
		}
	}
}

func TestExtractInteractiveOptions_BoundsAndSanitization(t *testing.T) {
	deep := strings.Repeat(`{"a":`, 20) + `"x"` + strings.Repeat(`}`, 20)
	oversized := `{"display_text":"` + strings.Repeat("x", maxNativeFlowJSONBytes+100) + `","id":"big"}`
	im := &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String("Bounded")},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
					{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(deep)},
					{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(oversized)},
					{Name: proto.String("galaxy_message"), ButtonParamsJSON: proto.String(deep)},
					{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String("{\"display_text\":\"Line1\\nLine2\\u202e\\u200b \U0001f468\u200d\U0001f469\",\"id\":\"id-1\\r\\n\"}")},
				},
			},
		},
	}
	got := extractInteractiveOptions(&waE2E.Message{InteractiveMessage: im})
	if got == nil || len(got.Options) != 2 {
		t.Fatalf("got = %+v, want 2 options (form + sanitized quick_reply)", got)
	}
	if got.Options[0].Kind != optionKindForm || got.Options[0].Label != "" {
		t.Fatalf("deep form = %+v", got.Options[0])
	}
	if want := "Line1 Line2 \U0001f468\u200d\U0001f469"; got.Options[1].Label != want || got.Options[1].ID != "id-1" {
		t.Fatalf("sanitized option = %+v, want label=%q id=%q", got.Options[1], want, "id-1")
	}

	// Verify the 64-option cap with short buttons.
	var shortButtons []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton
	for range maxInteractiveOptions + 20 {
		shortButtons = append(shortButtons, &waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
			Name:             proto.String("quick_reply"),
			ButtonParamsJSON: proto.String(`{"display_text":"Ok","id":"b"}`),
		})
	}
	shortCapped := extractInteractiveOptions(&waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{Buttons: shortButtons},
		},
	}})
	if shortCapped == nil || len(shortCapped.Options) != maxInteractiveOptions {
		t.Fatalf("short option count = %v, want %d", shortCapped, maxInteractiveOptions)
	}

	// Verify 64 KiB JSON cap trims both stored interactive_options and rendered content to the exact same prefix.
	var many []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton
	longURL := "https://example.com/" + strings.Repeat("a", 1900)
	for range maxInteractiveOptions {
		many = append(many, &waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
			Name:             proto.String("cta_url"),
			ButtonParamsJSON: proto.String(`{"display_text":"` + strings.Repeat("L", 300) + `","url":"` + longURL + `"}`),
		})
	}
	bigMsg := &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{Buttons: many},
		},
	}}
	ex := extractMessage(bigMsg, time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), "BIG1")
	if ex.interactiveOptions == nil || len(ex.interactiveOptions.Options) == 0 || len(ex.interactiveOptions.Options) >= maxInteractiveOptions {
		t.Fatalf("expected 64 KiB trim below %d options, got %+v", maxInteractiveOptions, ex.interactiveOptions)
	}
	if len([]rune(ex.interactiveOptions.Options[0].Label)) != maxOptionLabelRunes {
		t.Fatalf("label rune len = %d, want %d", len([]rune(ex.interactiveOptions.Options[0].Label)), maxOptionLabelRunes)
	}
	encoded, ok := ex.interactiveOptions.column().(string)
	if !ok || len(encoded) == 0 || len(encoded) > maxInteractiveOptionsJSONBytes {
		t.Fatalf("encoded len = %d (ok=%v), want 1..%d", len(encoded), ok, maxInteractiveOptionsJSONBytes)
	}
	var decoded interactiveOptions
	if err := json.Unmarshal([]byte(encoded), &decoded); err != nil || len(decoded.Options) != len(ex.interactiveOptions.Options) {
		t.Fatalf("bounded JSON invalid: %v (decoded=%d extracted=%d)", err, len(decoded.Options), len(ex.interactiveOptions.Options))
	}
	if gotRendered := strings.Count(ex.content, " | ") + 1; gotRendered != len(decoded.Options) {
		t.Fatalf("rendered options = %d, stored JSON options = %d (must match)", gotRendered, len(decoded.Options))
	}
	if len(ex.content) > maxInteractiveOptionsJSONBytes {
		t.Fatalf("rendered content len = %d exceeds %d", len(ex.content), maxInteractiveOptionsJSONBytes)
	}
}

func TestHandleMessage_StoresInteractiveOptionsAndLeavesPlainNull(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	if on, err := ensureMessagesFTS(ms.db); err != nil || !on {
		t.Fatalf("ensureMessagesFTS = %v, %v", on, err)
	}
	b := testBridge(t, client, ms, testLogger())

	deliver := func(id string, m *waE2E.Message) {
		msg := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "")
		msg.Info.ID = id
		msg.Message = m
		b.handleMessage(msg)
	}

	deliver("BTN1", &waE2E.Message{ButtonsMessage: sampleButtonsMessage()})
	deliver("NOBODY1", &waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{
		Buttons: []*waE2E.ButtonsMessage_Button{
			{ButtonID: proto.String("only-btn"), ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("Proceed")}},
		},
	}})
	deliver("EPHLIST1", &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{
		Message: &waE2E.Message{ListMessage: sampleListMessage()},
	}})
	deliver("PLAIN1", &waE2E.Message{Conversation: proto.String("just text")})

	if got := b.metrics.messagesStored.Load(); got != 4 {
		t.Fatalf("messagesStored = %d, want 4", got)
	}

	readRow := func(id string) (string, sql.NullString) {
		t.Helper()
		var content string
		var raw sql.NullString
		if err := ms.db.QueryRow(`SELECT content, interactive_options FROM messages WHERE id = ? AND chat_jid = ?`, id, phonePN.String()).
			Scan(&content, &raw); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return content, raw
	}

	content, raw := readRow("BTN1")
	if !strings.Contains(content, "[Options: 1) Consultation (id=btn-consult) | 2) Lab Exam (id=btn-exam)]") {
		t.Fatalf("BTN1 content = %q", content)
	}
	if !raw.Valid {
		t.Fatal("BTN1 interactive_options is NULL")
	}
	var parsed interactiveOptions
	if err := json.Unmarshal([]byte(raw.String), &parsed); err != nil {
		t.Fatalf("unmarshal BTN1: %v", err)
	}
	if parsed.MessageType != interactiveTypeButtons || len(parsed.Options) != 2 {
		t.Fatalf("BTN1 parsed = %+v", parsed)
	}

	nobodyContent, nobodyRaw := readRow("NOBODY1")
	if nobodyContent != "[Options: 1) Proceed (id=only-btn)]" || !nobodyRaw.Valid {
		t.Fatalf("NOBODY1 = (%q, %+v)", nobodyContent, nobodyRaw)
	}

	ephContent, ephRaw := readRow("EPHLIST1")
	if !strings.Contains(ephContent, "Central — Open 08:00-18:00 (id=row-central)") || !ephRaw.Valid {
		t.Fatalf("EPHLIST1 = (%q, %+v)", ephContent, ephRaw)
	}

	_, plainRaw := readRow("PLAIN1")
	if plainRaw.Valid {
		t.Fatalf("PLAIN1 interactive_options = %q, want NULL", plainRaw.String)
	}

	// FTS5 indexes option labels and descriptions via content.
	var hits int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'Consultation'`).Scan(&hits); err != nil || hits != 1 {
		t.Fatalf("FTS match Consultation = %d, %v", hits, err)
	}

	// A replay without interactive_options preserves the stored JSON.
	ts := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if err := ms.StoreMessage(storedMessage{
		ID: "BTN1", ChatJID: phonePN.String(), Sender: phonePN.String(),
		Content: content, Timestamp: ts, InteractiveOptions: nil,
	}); err != nil {
		t.Fatalf("replay upsert: %v", err)
	}
	_, afterReplay := readRow("BTN1")
	if !afterReplay.Valid || afterReplay.String != raw.String {
		t.Fatalf("replay clobbered interactive_options: got %+v want %q", afterReplay, raw.String)
	}
}

func TestHandleHistorySync_StoresInteractiveOptions(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, testLogger())
	b.MediaAutoDownload = false

	fixture := largeHistoryFixture(3)
	msgs := fixture.Data.Conversations[0].Messages
	msgs[0].Message.Message = &waE2E.Message{InteractiveMessage: sampleInteractiveMessage()}
	msgs[1].Message.Message = &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{
		Message: &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{HydratedTemplate: sampleHydratedTemplate()}},
	}}
	msgs[2].Message.Message = &waE2E.Message{Conversation: proto.String("plain history")}

	b.handleHistorySync(fixture)

	for _, tc := range []struct {
		id       string
		wantType string
		wantText string
	}{
		{"H0", interactiveTypeInteractive, "Visit (link: https://example.com)"},
		{"H1", interactiveTypeTemplate, "Confirm (id=tpl-yes)"},
		{"H2", "", "plain history"},
	} {
		var content string
		var raw sql.NullString
		if err := ms.db.QueryRow(`SELECT content, interactive_options FROM messages WHERE id = ? AND chat_jid = ?`, tc.id, phonePN.String()).
			Scan(&content, &raw); err != nil {
			t.Fatalf("read %s: %v", tc.id, err)
		}
		if !strings.Contains(content, tc.wantText) {
			t.Fatalf("%s content = %q, want %q", tc.id, content, tc.wantText)
		}
		if tc.wantType == "" {
			if raw.Valid {
				t.Fatalf("%s expected NULL interactive_options, got %q", tc.id, raw.String)
			}
			continue
		}
		if !raw.Valid {
			t.Fatalf("%s expected interactive_options, got NULL", tc.id)
		}
		var parsed interactiveOptions
		if err := json.Unmarshal([]byte(raw.String), &parsed); err != nil || parsed.MessageType != tc.wantType {
			t.Fatalf("%s parsed = %+v (err=%v), want type %q", tc.id, parsed, err, tc.wantType)
		}
	}
}

func TestEnsureMessageStoreSchema_AddsInteractiveOptionsColumn(t *testing.T) {
	ms := newTestMessageStore(t)
	if _, err := ms.db.Exec(`ALTER TABLE messages DROP COLUMN interactive_options`); err != nil {
		t.Fatalf("drop messages column: %v", err)
	}
	if _, err := ms.db.Exec(`ALTER TABLE pending_edits DROP COLUMN interactive_options`); err != nil {
		t.Fatalf("drop pending_edits column: %v", err)
	}
	for range 2 {
		if err := ensureMessageStoreSchema(ms.db); err != nil {
			t.Fatalf("ensureMessageStoreSchema: %v", err)
		}
	}
	var pendingColCount int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('pending_edits') WHERE name = 'interactive_options'`).Scan(&pendingColCount); err != nil || pendingColCount != 1 {
		t.Fatalf("pending_edits.interactive_options column count = %d, %v", pendingColCount, err)
	}
	ts := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if err := ms.StoreChat(phonePN.String(), "Alice", ts); err != nil {
		t.Fatal(err)
	}
	ex := extractMessage(&waE2E.Message{ButtonsMessage: sampleButtonsMessage()}, ts, "MIG1")
	if err := persistMessage(ms, "MIG1", phonePN.String(), phonePN.String(), ts, false, ex, false, testLogger()); err != nil {
		t.Fatalf("persist after migration: %v", err)
	}
	var raw sql.NullString
	if err := ms.db.QueryRow(`SELECT interactive_options FROM messages WHERE id = 'MIG1' AND chat_jid = ?`, phonePN.String()).Scan(&raw); err != nil || !raw.Valid {
		t.Fatalf("interactive_options after migration = (%+v, %v)", raw, err)
	}
}

func TestLIDChatMigration_PreservesInteractiveOptions(t *testing.T) {
	ms := newTestMessageStore(t)
	waPath := lidCollisionMapping(t)

	for _, chat := range []string{"111@lid", "222@s.whatsapp.net"} {
		if _, err := ms.db.Exec(`INSERT INTO chats(jid, name) VALUES (?, 'Alice')`, chat); err != nil {
			t.Fatal(err)
		}
	}
	optsJSON := `{"message_type":"buttons","options":[{"kind":"button","id":"b1","label":"Yes"}]}`
	// Non-colliding row under LID chat.
	if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,content,timestamp,is_from_me,interactive_options) VALUES ('MOVE1','111@lid','111','lid','Pick\n[Options: 1) Yes (id=b1)]','2026-12-08 10:00:00+00:00',0,?)`, optsJSON); err != nil {
		t.Fatal(err)
	}
	// Colliding empty stub under PN chat should adopt source interactive_options.
	if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,content,timestamp,is_from_me) VALUES ('STUB1','222@s.whatsapp.net','222','','2026-12-08 10:00:00+00:00',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,content,timestamp,is_from_me,interactive_options) VALUES ('STUB1','111@lid','111','lid','Pick\n[Options: 1) Yes (id=b1)]','2026-12-08 10:00:00+00:00',0,?)`, optsJSON); err != nil {
		t.Fatal(err)
	}
	// Colliding newer edit on LID row editing interactive message to plain text clears stale options.
	if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,content,timestamp,is_from_me,message_edit_timestamp,interactive_options) VALUES ('CLEAR_EDIT','222@s.whatsapp.net','222','s.whatsapp.net','Pick\n[Options: 1) Yes (id=b1)]','2026-12-08 10:00:00+00:00',0,0,?)`, optsJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,content,timestamp,is_from_me,message_edit_timestamp,original_content,interactive_options) VALUES ('CLEAR_EDIT','111@lid','111','lid','Plain replacement','2026-12-08 10:00:00+00:00',0,50,'Pick\n[Options: 1) Yes (id=b1)]',NULL)`); err != nil {
		t.Fatal(err)
	}
	// Colliding newer edit on LID row adding interactive options updates PN row.
	if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,content,timestamp,is_from_me,message_edit_timestamp,interactive_options) VALUES ('ADD_EDIT','222@s.whatsapp.net','222','s.whatsapp.net','Plain original','2026-12-08 10:00:00+00:00',0,0,NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,content,timestamp,is_from_me,message_edit_timestamp,original_content,interactive_options) VALUES ('ADD_EDIT','111@lid','111','lid','Pick\n[Options: 1) Yes (id=b1)]','2026-12-08 10:00:00+00:00',0,50,'Plain original',?)`, optsJSON); err != nil {
		t.Fatal(err)
	}

	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(waPath, testLogger()); err != nil {
		t.Fatalf("MigrateLegacyLIDChatsToPhoneJIDs: %v", err)
	}
	for _, id := range []string{"MOVE1", "STUB1", "ADD_EDIT"} {
		var got sql.NullString
		if err := ms.db.QueryRow(`SELECT interactive_options FROM messages WHERE id = ? AND chat_jid = '222@s.whatsapp.net'`, id).Scan(&got); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if !got.Valid || got.String != optsJSON {
			t.Fatalf("%s interactive_options = %+v, want %q", id, got, optsJSON)
		}
	}
	var cleared sql.NullString
	if err := ms.db.QueryRow(`SELECT interactive_options FROM messages WHERE id = 'CLEAR_EDIT' AND chat_jid = '222@s.whatsapp.net'`).Scan(&cleared); err != nil {
		t.Fatalf("read CLEAR_EDIT: %v", err)
	}
	if cleared.Valid {
		t.Fatalf("CLEAR_EDIT interactive_options = %q, want NULL", cleared.String)
	}
}

func TestInteractiveOptions_EditPathsUpdateAndClear(t *testing.T) {
	ms := newTestMessageStore(t)
	ts := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	chat := phonePN.String()
	if err := ms.StoreChat(chat, "Alice", ts); err != nil {
		t.Fatal(err)
	}

	// Store interactive ButtonsMessage, edit to plain text (clears interactive_options),
	// then edit to ListMessage (updates interactive_options).
	ex := extractMessage(&waE2E.Message{ButtonsMessage: sampleButtonsMessage()}, ts, "EDIT1")
	if err := persistMessage(ms, "EDIT1", chat, chat, ts, false, ex, false, testLogger()); err != nil {
		t.Fatal(err)
	}
	plainEdit := &waE2E.ProtocolMessage{
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:           &waCommon.MessageKey{ID: proto.String("EDIT1")},
		EditedMessage: &waE2E.Message{Conversation: proto.String("replaced with plain text")},
		TimestampMS:   proto.Int64(ts.Add(time.Minute).UnixMilli()),
	}
	if err := ms.ApplyMessageEdit(chat, chat, false, plainEdit, ts.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var content string
	var raw sql.NullString
	if err := ms.db.QueryRow(`SELECT content, interactive_options FROM messages WHERE id = 'EDIT1' AND chat_jid = ?`, chat).Scan(&content, &raw); err != nil {
		t.Fatal(err)
	}
	if content != "replaced with plain text" || raw.Valid {
		t.Fatalf("after plain edit: content=%q interactive_options=%+v, want NULL", content, raw)
	}

	listEdit := &waE2E.ProtocolMessage{
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:           &waCommon.MessageKey{ID: proto.String("EDIT1")},
		EditedMessage: &waE2E.Message{ListMessage: sampleListMessage()},
		TimestampMS:   proto.Int64(ts.Add(2 * time.Minute).UnixMilli()),
	}
	if err := ms.ApplyMessageEdit(chat, chat, false, listEdit, ts.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := ms.db.QueryRow(`SELECT content, interactive_options FROM messages WHERE id = 'EDIT1' AND chat_jid = ?`, chat).Scan(&content, &raw); err != nil {
		t.Fatal(err)
	}
	var parsed interactiveOptions
	if !raw.Valid || json.Unmarshal([]byte(raw.String), &parsed) != nil || parsed.MessageType != interactiveTypeList {
		t.Fatalf("after list edit: content=%q interactive_options=%+v", content, raw)
	}

	// Outbound UpdateMessageContent (/api/edit) clears interactive_options to NULL.
	exOwn := extractMessage(&waE2E.Message{ButtonsMessage: sampleButtonsMessage()}, ts, "OWN_EDIT1")
	if err := persistMessage(ms, "OWN_EDIT1", chat, selfPhone.String(), ts, true, exOwn, false, testLogger()); err != nil {
		t.Fatal(err)
	}
	if err := ms.UpdateMessageContent("OWN_EDIT1", chat, "edited outbound", ts.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := ms.db.QueryRow(`SELECT content, interactive_options FROM messages WHERE id = 'OWN_EDIT1' AND chat_jid = ?`, chat).Scan(&content, &raw); err != nil {
		t.Fatal(err)
	}
	if content != "edited outbound" || raw.Valid {
		t.Fatalf("after UpdateMessageContent: content=%q interactive_options=%+v, want NULL", content, raw)
	}
}

func TestInteractiveOptions_PendingEditsDeferConsumeAndMigrate(t *testing.T) {
	ms := newTestMessageStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	ms.pendingNow = func() time.Time { return now }
	chat := phonePN.String()
	if err := ms.StoreChat(chat, "Alice", now); err != nil {
		t.Fatal(err)
	}

	// 1. Deferred plain-text edit clears interactive_options when interactive original arrives.
	deferPlain := &waE2E.ProtocolMessage{
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:           &waCommon.MessageKey{ID: proto.String("DEFER_CLEAR")},
		EditedMessage: &waE2E.Message{Conversation: proto.String("now plain")},
		TimestampMS:   proto.Int64(now.Add(time.Minute).UnixMilli()),
	}
	if err := ms.ApplyMessageEdit(chat, chat, false, deferPlain, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	exInteractive := extractMessage(&waE2E.Message{ButtonsMessage: sampleButtonsMessage()}, now, "DEFER_CLEAR")
	if err := persistMessage(ms, "DEFER_CLEAR", chat, chat, now, false, exInteractive, false, testLogger()); err != nil {
		t.Fatal(err)
	}
	var content string
	var raw sql.NullString
	if err := ms.db.QueryRow(`SELECT content, interactive_options FROM messages WHERE id = 'DEFER_CLEAR' AND chat_jid = ?`, chat).Scan(&content, &raw); err != nil {
		t.Fatal(err)
	}
	if content != "now plain" || raw.Valid {
		t.Fatalf("DEFER_CLEAR = (%q, %+v), want plain with NULL options", content, raw)
	}

	// 2. Deferred interactive edit populates interactive_options when plain original arrives.
	deferInteractive := &waE2E.ProtocolMessage{
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:           &waCommon.MessageKey{ID: proto.String("DEFER_ADD")},
		EditedMessage: &waE2E.Message{ButtonsMessage: sampleButtonsMessage()},
		TimestampMS:   proto.Int64(now.Add(time.Minute).UnixMilli()),
	}
	if err := ms.ApplyMessageEdit(chat, chat, false, deferInteractive, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	exPlain := extractMessage(&waE2E.Message{Conversation: proto.String("plain first")}, now, "DEFER_ADD")
	if err := persistMessage(ms, "DEFER_ADD", chat, chat, now, false, exPlain, false, testLogger()); err != nil {
		t.Fatal(err)
	}
	if err := ms.db.QueryRow(`SELECT content, interactive_options FROM messages WHERE id = 'DEFER_ADD' AND chat_jid = ?`, chat).Scan(&content, &raw); err != nil {
		t.Fatal(err)
	}
	var parsed interactiveOptions
	if !raw.Valid || json.Unmarshal([]byte(raw.String), &parsed) != nil || parsed.MessageType != interactiveTypeButtons {
		t.Fatalf("DEFER_ADD = (%q, %+v), want buttons options", content, raw)
	}

	// 3. migratePendingMetadataChats preserves interactive_options across LID->PN pending edit migration.
	waPath := lidCollisionMapping(t)
	if _, err := ms.db.Exec(`INSERT INTO chats(jid, name) VALUES ('111@lid', 'Alice'), ('222@s.whatsapp.net', 'Alice')`); err != nil {
		t.Fatal(err)
	}
	deferLID := &waE2E.ProtocolMessage{
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:           &waCommon.MessageKey{ID: proto.String("MIG_DEFER")},
		EditedMessage: &waE2E.Message{ListMessage: sampleListMessage()},
		TimestampMS:   proto.Int64(now.Add(time.Minute).UnixMilli()),
	}
	if err := ms.ApplyMessageEdit("111@lid", "111@lid", false, deferLID, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(waPath, testLogger()); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{
		ID: "MIG_DEFER", ChatJID: "222@s.whatsapp.net", Sender: "222@s.whatsapp.net",
		EditAuthorAlias: "111@lid", Content: "original before edit", Timestamp: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.db.QueryRow(`SELECT content, interactive_options FROM messages WHERE id = 'MIG_DEFER' AND chat_jid = '222@s.whatsapp.net'`).Scan(&content, &raw); err != nil {
		t.Fatal(err)
	}
	if !raw.Valid || json.Unmarshal([]byte(raw.String), &parsed) != nil || parsed.MessageType != interactiveTypeList {
		t.Fatalf("MIG_DEFER after LID migration = (%q, %+v), want list options", content, raw)
	}
}

func TestBodylessCarouselMessageIsNotDropped(t *testing.T) {
	msg := &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		InteractiveMessage: &waE2E.InteractiveMessage_CarouselMessage_{
			CarouselMessage: &waE2E.InteractiveMessage_CarouselMessage{
				Cards: []*waE2E.InteractiveMessage{
					{InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
						NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
							Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
								{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(`{"display_text":"Pick A","id":"a"}`)},
							},
						},
					}},
				},
			},
		},
	}}
	ex := extractMessage(msg, time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), "CAR1")
	if ex.empty() {
		t.Fatal("bodyless carousel with card buttons was marked empty")
	}
	if ex.content != "[Options: 1) Pick A (id=a)]" {
		t.Fatalf("content = %q", ex.content)
	}
	if ex.unhandledType != "" || ex.unhandledPlaceholder {
		t.Fatalf("bodyless carousel triggered unhandled fallback: type=%q placeholder=%v", ex.unhandledType, ex.unhandledPlaceholder)
	}
}

func TestOperatorExport_IncludesInteractiveOptions(t *testing.T) {
	b, server := archiveFixture(t, false)
	optsJSON := `{"message_type":"buttons","options":[{"kind":"button","id":"b1","label":"Yes"}]}`
	if _, err := b.Store.db.Exec(`INSERT INTO messages(id,chat_jid,timestamp,content,interactive_options) VALUES ('INT1','111@s.whatsapp.net','2026-10-02 00:00:00+00:00','Pick\n[Options: 1) Yes (id=b1)]',?)`, optsJSON); err != nil {
		t.Fatal(err)
	}
	response := archiveRequest(t, server, "GET", "/operator/v1/export")
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range archive.File {
		if file.Name != "messages.jsonl" {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close() }()
		decoder := json.NewDecoder(reader)
		foundInteractive, foundPlain := false, false
		for decoder.More() {
			var row map[string]any
			if err := decoder.Decode(&row); err != nil {
				t.Fatal(err)
			}
			switch row["id"] {
			case "INT1":
				opts, ok := row["interactive_options"].(map[string]any)
				if !ok || opts["message_type"] != "buttons" {
					t.Fatalf("exported interactive_options = %#v", row["interactive_options"])
				}
				foundInteractive = true
			case "A":
				if row["interactive_options"] != nil {
					t.Fatalf("plain row interactive_options = %#v, want nil", row["interactive_options"])
				}
				foundPlain = true
			}
		}
		if !foundInteractive || !foundPlain {
			t.Fatalf("foundInteractive=%v foundPlain=%v", foundInteractive, foundPlain)
		}
	}
}
