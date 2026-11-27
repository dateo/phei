package microsoft

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/url"
	"os"
)

// ManifestCommand writes the Teams app package (manifest and icons) an admin
// uploads to Teams to install the bot for users.
func ManifestCommand(args []string) error {
	fs := flag.NewFlagSet("manifest", flag.ContinueOnError)
	appID := fs.String("app-id", "", "the bot's app (client) id (required)")
	teamsID := fs.String("teams-app-id", "", "the Teams app id (default: the bot's app id)")
	website := fs.String("website", "", "https URL of the developer's website (required by Teams)")
	privacy := fs.String("privacy", "", "https URL of the privacy statement (default: website)")
	terms := fs.String("terms", "", "https URL of the terms of use (default: website)")
	developer := fs.String("developer", "phei", "developer name shown in Teams")
	version := fs.String("version", "1.0.0", "app package version; raise it for every upload")
	out := fs.String("o", "phei-teams.zip", "output file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *appID == "" || *website == "" {
		return errors.New("-app-id and -website are required")
	}
	for _, u := range []*string{website, privacy, terms} {
		if *u == "" {
			*u = *website
		}
		if p, err := url.Parse(*u); err != nil || p.Scheme != "https" {
			return fmt.Errorf("%q is not an https URL", *u)
		}
	}
	if *teamsID == "" {
		*teamsID = *appID
	}
	pkg, err := manifestZip(manifestInput{
		TeamsAppID: *teamsID, AppID: *appID, Developer: *developer, Version: *version,
		Website: *website, Privacy: *privacy, Terms: *terms,
	})
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, pkg, 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", *out)
	return nil
}

type manifestInput struct {
	TeamsAppID, AppID, Developer, Version, Website, Privacy, Terms string
}

const accent = "#2F6FDE"

func manifest(in manifestInput) map[string]any {
	return map[string]any{
		"$schema":         "https://developer.microsoft.com/en-us/json-schemas/teams/v1.17/MicrosoftTeams.schema.json",
		"manifestVersion": "1.17",
		"version":         in.Version,
		"id":              in.TeamsAppID,
		"developer": map[string]string{
			"name": in.Developer, "websiteUrl": in.Website, "privacyUrl": in.Privacy, "termsOfUseUrl": in.Terms,
		},
		"name": map[string]string{"short": "phei", "full": "phei: your agents' questions and progress"},
		"description": map[string]string{
			"short": "Answer your AI agents' questions and follow their work.",
			"full": "phei brings you the questions your AI agents need answered and keeps you posted on their work. " +
				"Answer with the buttons on each card; a question answered anywhere else updates here too.",
		},
		"icons":       map[string]string{"color": "color.png", "outline": "outline.png"},
		"accentColor": accent,
		"bots": []any{map[string]any{
			"botId":              in.AppID,
			"scopes":             []string{"personal"},
			"isNotificationOnly": false,
			"supportsFiles":      false,
		}},
		"permissions": []string{"identity", "messageTeamMembers"},
	}
}

func manifestZip(in manifestInput) ([]byte, error) {
	m, err := json.MarshalIndent(manifest(in), "", "  ")
	if err != nil {
		return nil, err
	}
	colorPNG, err := icon(192, false)
	if err != nil {
		return nil, err
	}
	outlinePNG, err := icon(32, true)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{"manifest.json": m, "color.png": colorPNG, "outline.png": outlinePNG} {
		w, err := zw.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// icon draws the app icon: a white ring (a runner's lap) on the accent
// color, or for the outline icon, the white ring on transparent as Teams
// requires.
func icon(size int, outline bool) ([]byte, error) {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	bg := color.NRGBA{0x2F, 0x6F, 0xDE, 0xFF}
	white := color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF}
	c := float64(size) / 2
	outer, inner := float64(size)*0.34, float64(size)*0.22
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			r := math.Hypot(float64(x)+0.5-c, float64(y)+0.5-c)
			switch {
			case r <= outer && r >= inner:
				img.Set(x, y, white)
			case !outline:
				img.Set(x, y, bg)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
