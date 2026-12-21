package main

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/xerrors"

	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/membership"
)

const (
	envMembersOrg   = "FAUCET_MEMBERS_ORG"
	envMembersAppID = "FAUCET_MEMBERS_APP_ID"
	envMembersKey   = "FAUCET_MEMBERS_PRIVATE_KEY"
)

func loadMembersConfig(getenv func(string) string, cfg *config) error {
	org, appID, key := getenv(envMembersOrg), getenv(envMembersAppID), getenv(envMembersKey)
	if org == "" && appID == "" && key == "" {
		return nil
	}
	if org == "" || appID == "" || key == "" || cfg.cronSecret == "" {
		return xerrors.Errorf("membership filters require %s, %s, %s and %s", envMembersOrg, envMembersAppID, envMembersKey, envCronSecret)
	}
	login, rawID, _ := strings.Cut(org, "#")
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != rawID || login == "" {
		return xerrors.Errorf("%s must be login#accountID", envMembersOrg)
	}
	pem, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return xerrors.Errorf("%s must be a base64-encoded PEM key", envMembersKey)
	}
	syncer, err := membership.New(membership.Config{
		BaseURL: cfg.githubAPI, AppID: appID, Login: login, OrgID: id, PrivateKey: pem,
		Client: &http.Client{Timeout: githubTimeout}, Clock: quartz.NewReal(),
	})
	if err != nil {
		return xerrors.Errorf("%s, %s and %s: %w", envMembersOrg, envMembersAppID, envMembersKey, err)
	}
	cfg.members = syncer
	cfg.memberOrg = faucet.Owner{ID: id, Login: login}
	return nil
}
