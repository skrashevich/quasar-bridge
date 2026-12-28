package main

import "testing"

func TestProviderCommandDetails(t *testing.T) {
	for _, tc := range []struct {
		text, action, query string
		kind                Kind
	}{
		{"включи https://soundcloud.com/artist/song", "resolve", "https://soundcloud.com/artist/song", TrackKind},
		{"ВКЛЮЧИ https://on.soundcloud.com/AbCdE?Token=MiXeD&Other=Aa", "resolve", "https://on.soundcloud.com/AbCdE?Token=MiXeD&Other=Aa", TrackKind},
		{"PLAY HTTPS://ON.SOUNDCLOUD.COM/AbCdE?Token=MiXeD", "resolve", "https://on.soundcloud.com/AbCdE?Token=MiXeD", TrackKind},
		{"включи артиста First на саундклауде", "search", "first", ArtistKind},
		{"найди песню First SoundCloud", "search", "first", TrackKind},
		{"включи плейлист Collection SoundCloud", "search", "collection", PlaylistKind},
		{"включи альбом Collection SoundCloud", "search", "collection", AlbumKind},
		{"включи избранное SoundCloud", "likes", "", TrackKind},
	} {
		t.Run(tc.text, func(t *testing.T) {
			c := parseProviderCommand(tc.text)
			if c.action != tc.action || c.query != tc.query || c.kind != tc.kind {
				t.Fatalf("got %+v", c)
			}
		})
	}
}

func TestVoiceOverridesStaticArguments(t *testing.T) {
	r := request{Method: "select", Text: "Саундклауд номер два"}
	r.Args.Number = 1
	if c := r.command(); c.action != "select" || c.number != 2 {
		t.Fatal(c)
	}
	r.Context.Prefix = "саундклауд номер"
	r.Text = "Саундклауд номер 4"
	if c := r.command(); c.number != 4 {
		t.Fatal(c)
	}
	r.Text = "Саундклауд номер"
	if c := r.command(); c.action != "" {
		t.Fatal(c)
	}
	r = request{Method: "favorite", Text: "Саундклауд убери лайк"}
	r.Args.Action = "like"
	if c := r.command(); c.action != "unlike" {
		t.Fatal(c)
	}
	r.Text = ""
	if c := r.command(); c.action != "like" {
		t.Fatal(c)
	}
}
