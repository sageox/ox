package read

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPlaybackParticipantsAndAttributionDecoding(t *testing.T) {
	t.Run("playbackRole accepts presenter and collaborator only", func(t *testing.T) {
		require.Equal(t, ParticipantRolePresenter, playbackRole(ParticipantRolePresenter))
		require.Equal(t, ParticipantRoleCollaborator, playbackRole(ParticipantRoleCollaborator))
		require.Equal(t, "", playbackRole("observer"))
		require.Equal(t, "", playbackRole(""))
	})

	t.Run("playbackParticipants validates, deduplicates, bounds, and caps entries", func(t *testing.T) {
		require.Nil(t, playbackParticipants(nil))
		require.Nil(t, playbackParticipants(json.RawMessage(`"not-an-array"`)))

		raw := json.RawMessage(`[
			{"key":"p0","user_id":"usr_a","display_name":"Alex","role":"presenter","has_pointer":true,"color_index":2,"click_count":5},
			{"key":"p0","user_id":"usr_dup","display_name":"Duplicate","role":"collaborator"},
			{"key":"","display_name":"NoKey"},
			{"key":"p_noname","display_name":""},
			{"key":"p1","user_id":"usr_b","display_name":"Dana","role":"collaborator","color_index":999,"click_count":-1},
			{"key":"p2","display_name":"Sam","role":"unknown","color_index":0,"click_count":1}
		]`)
		got := playbackParticipants(raw)
		require.Len(t, got, 3)
		require.Equal(t, WalkthroughParticipant{
			Key:         "p0",
			UserID:      "usr_a",
			DisplayName: "Alex",
			Role:        ParticipantRolePresenter,
			HasPointer:  true,
			ColorIndex:  2,
			ClickCount:  5,
		}, got[0])
		require.Equal(t, 0, got[1].ColorIndex)
		require.Equal(t, 0, got[1].ClickCount)
		require.Equal(t, "", got[2].Role)
		require.Equal(t, 1, got[2].ClickCount)
	})

	t.Run("playbackParticipants enforces maxPlaybackParticipants cap", func(t *testing.T) {
		items := make([]map[string]any, 0, maxPlaybackParticipants+5)
		for i := 0; i < maxPlaybackParticipants+5; i++ {
			items = append(items, map[string]any{
				"key":          fmt.Sprintf("p%d", i),
				"display_name": fmt.Sprintf("User %d", i),
				"role":         ParticipantRoleCollaborator,
			})
		}
		raw, err := json.Marshal(items)
		require.NoError(t, err)
		got := playbackParticipants(raw)
		require.Len(t, got, maxPlaybackParticipants)
	})

	t.Run("playbackActorRaw and playbackActor handle valid, empty, nil, and malformed inputs", func(t *testing.T) {
		require.Nil(t, playbackActor(nil))
		require.Nil(t, playbackActorRaw(nil))
		require.Nil(t, playbackActorRaw(json.RawMessage(`"not-an-object"`)))
		require.Nil(t, playbackActorRaw(json.RawMessage(`{"participant_key": 123}`)))
		require.Nil(t, playbackActorRaw(json.RawMessage(`{"role":"presenter"}`)))

		actor := playbackActorRaw(json.RawMessage(`{"participant_key":"p1","display_name":"Ana","role":"collaborator","user_id":"usr_ana"}`))
		require.Equal(t, &WalkthroughActor{
			ParticipantKey: "p1",
			DisplayName:    "Ana",
			Role:           ParticipantRoleCollaborator,
			UserID:         "usr_ana",
		}, actor)
	})

	t.Run("playbackSpeakerRaw decodes strings and ignores wrong JSON types", func(t *testing.T) {
		require.Equal(t, "", playbackSpeakerRaw(nil))
		require.Equal(t, "", playbackSpeakerRaw(json.RawMessage(`   `)))
		require.Equal(t, "", playbackSpeakerRaw(json.RawMessage(`42`)))
		require.Equal(t, "Dana", playbackSpeakerRaw(json.RawMessage(`"Dana"`)))
	})
}
