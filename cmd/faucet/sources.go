package main

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/inbound"
)

const sourcesUsage = `usage:
  faucet sources add <name>
  faucet sources list
  faucet sources rotate <name> [-now]
  faucet sources remove <name>
  faucet sources remove -id <source ID>
  faucet sources allow <name> -user <GitHub login>
  faucet sources deny <name> -user <GitHub login>[#<user ID>]
  faucet sources keys [-use <fingerprint>]

A source is a sender of Standard Webhooks, such as a SaaS product. Its name is
a part of the URL that the sender posts to, and of the MCP endpoint that
agents read it at.
The commands read DATABASE_URL and Superblink Events' public URL as the server does:
FAUCET_PUBLIC_URL, or on Vercel production https://$VERCEL_PROJECT_PRODUCTION_URL.
add prints both URLs: url is the one to register at the sender. Then it asks for the signing
secret that the sender shows, which starts with whsec_. With no secret yet,
press Enter and set it later with rotate. Both read the secret from standard
input when that is no terminal. They encrypt it so that only the server can
read it, which needs FAUCET_WEBHOOK_KEY set on the server and not here.
rotate sets a new secret. The one before it works for another 24 hours, or
with -now no longer.
remove deletes the source with its events, its secrets and the subscriptions
of it. With -id it finishes a removal that failed.
allow lets a GitHub user read the source after a browser login, which nobody
can at first. deny takes that away and ends the user's subscriptions of it.
list shows the readers as <login>#<user ID>.
keys lists the keys that servers derived from their FAUCET_WEBHOOK_KEY, the
current one first. New secrets are encrypted to that one. A server that starts
with a new key makes it the current one. -use brings one back, after a server
started with a wrong key. A server whose key is not the current one logs the
fingerprint of its own.`

const (
	// replacedSecretLife is how long a secret works after its rotation, which
	// gives the operator time to switch the sender over.
	replacedSecretLife = 24 * time.Hour
	maxSecretInput     = 4 << 10
)

// gitHubUsers finds who holds a GitHub login now.
type gitHubUsers interface {
	UserByLogin(ctx context.Context, login string) (id int64, name string, err error)
}

// sourcesCommand is one run of "faucet sources", the operator's commands for
// the webhook sources.
type sourcesCommand struct {
	store     faucet.SourceStore
	users     gitHubUsers
	publicURL *url.URL
	now       time.Time
	stdin     io.Reader
	stdout    io.Writer
	stderr    io.Writer
}

func runSources(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || !isSourcesCommand(args[0]) {
		return xerrors.New(sourcesUsage)
	}
	githubAPI, err := loadGitHubAPI(getenv)
	if err != nil {
		return err
	}
	op, err := openOperator(ctx, getenv, stderr)
	if err != nil {
		return err
	}
	defer op.close()
	return sourcesCommand{
		store: op.store, users: faucet.TokenAuthorizer{BaseURL: githubAPI, Client: &http.Client{Timeout: githubTimeout}},
		publicURL: op.publicURL, now: time.Now(), stdin: stdin, stdout: stdout, stderr: stderr,
	}.run(ctx, args)
}

func isSourcesCommand(name string) bool {
	switch name {
	case "add", "list", "rotate", "remove", "allow", "deny", "keys":
		return true
	}
	return false
}

func (c sourcesCommand) run(ctx context.Context, args []string) error {
	switch args[0] {
	case "add":
		return c.add(ctx, args[1:])
	case "list":
		return c.list(ctx, args[1:])
	case "rotate":
		return c.rotate(ctx, args[1:])
	case "remove":
		return c.remove(ctx, args[1:])
	case "allow":
		return c.allow(ctx, args[1:])
	case "deny":
		return c.deny(ctx, args[1:])
	case "keys":
		return c.keys(ctx, args[1:])
	}
	return xerrors.New(sourcesUsage)
}

func (c sourcesCommand) add(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return xerrors.New(sourcesUsage)
	}
	name := args[0]
	if err := faucet.ValidateSourceName(name); err != nil {
		return err
	}
	// Before the source, so that a server that can open no secret gets none.
	key, err := c.key(ctx)
	if err != nil {
		return err
	}
	src, err := c.store.AddSource(ctx, name, c.now)
	if xerrors.Is(err, faucet.ErrSourceExists) {
		return xerrors.Errorf("a source named %s exists: set its secret with faucet sources rotate %s", name, name)
	}
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(c.stdout, "source_id: %d\nurl: %s\nmcp_url: %s\n", src.ID, c.sourceURL(src), c.at(faucet.SourceMCPPath(src.Name))); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(c.stderr, "Register url at the sender, which then shows its signing secret.\nNobody can read %s yet: let a user with faucet sources allow %s -user <GitHub login>, or a service with faucet clients create -grant source:%s <client-id>.\n", name, name, name); err != nil {
		return err
	}
	later := "set the secret with faucet sources rotate " + name
	secret, err := c.readSecret(ctx, "Signing secret (whsec_..., or Enter to set it later): ")
	switch {
	case err != nil:
		return xerrors.Errorf("%s is added without a secret, %s: %w", name, later, err)
	case secret == "":
		_, err := fmt.Fprintf(c.stderr, "%s has no secret: %s.\n", name, later)
		return err
	}
	if err := c.setSecret(ctx, key, src, secret, replacedSecretLife); err != nil {
		return xerrors.Errorf("%s is added without a secret, %s: %w", name, later, err)
	}
	_, err = fmt.Fprintf(c.stderr, "%s has its secret.\n", name)
	return err
}

func (c sourcesCommand) rotate(ctx context.Context, args []string) error {
	flags := c.flags("rotate <name> [-now]")
	atOnce := flags.Bool("now", false, "end the secrets before the new one at once, as for one that leaked")
	src, err := c.parse(ctx, flags, args)
	if err != nil {
		return err
	}
	key, err := c.key(ctx)
	if err != nil {
		return err
	}
	secrets, err := c.store.SourceSecrets(ctx, src.ID, c.now)
	if err != nil {
		return err
	}
	old := readable(secrets, key)
	secret, err := c.readSecret(ctx, "New signing secret (whsec_...): ")
	switch {
	case err != nil:
		return xerrors.Errorf("%s keeps the secret that it had: %w", src.Name, err)
	case secret == "":
		return xerrors.Errorf("no secret given, so %s keeps what it had", src.Name)
	}
	keep := replacedSecretLife
	if *atOnce {
		keep = 0
	}
	if err := c.setSecret(ctx, key, src, secret, keep); err != nil {
		return err
	}
	before := ""
	switch {
	case old > 0 && *atOnce:
		before = " The one before it works no longer."
	case old > 0:
		before = fmt.Sprintf(" The one before it works until %s.", c.now.Add(keep).UTC().Format(time.RFC3339))
	}
	_, err = fmt.Fprintf(c.stdout, "%s has a new secret.%s\n", src.Name, before)
	return err
}

func (c sourcesCommand) remove(ctx context.Context, args []string) error {
	flags := c.flags("remove <name>, or remove -id <source ID>")
	id := flags.Int64("id", 0, "the ID of a source whose removal failed, which its name no longer finds")
	var src faucet.Source
	if len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if err := flags.Parse(args); err != nil {
			return err
		}
		if *id <= 0 || flags.NArg() != 0 {
			return xerrors.New(sourcesUsage)
		}
		// A mistyped ID must not delete a source that is in use.
		sources, err := c.store.Sources(ctx)
		if err != nil {
			return err
		}
		for _, live := range sources {
			if live.ID == *id {
				return xerrors.Errorf("source %d is %s, which was not removed: to remove it, run faucet sources remove %s", live.ID, live.Name, live.Name)
			}
		}
		src.ID = *id
	} else {
		var err error
		if src, err = c.parse(ctx, flags, args); err != nil {
			return err
		}
		if *id != 0 {
			return xerrors.New("name the source or its -id, not both\n" + sourcesUsage)
		}
	}
	removed, err := c.store.RemoveSource(ctx, src.ID)
	switch {
	case xerrors.Is(err, faucet.ErrUnknownSource):
		return xerrors.Errorf("there is no source %d, and no event of it is left", src.ID)
	case removed.EventsLeft:
		return xerrors.Errorf("finish the removal with faucet sources remove -id %d: %w", src.ID, err)
	case err != nil:
		return xerrors.Errorf("%s is not removed: %w", src.Name, err)
	}
	_, err = fmt.Fprintf(c.stdout, "Source %d is removed with %d events and %d subscriptions.\n", src.ID, removed.Events, removed.Subscriptions)
	return err
}

func (c sourcesCommand) allow(ctx context.Context, args []string) error {
	flags := c.flags("allow <name> -user <GitHub login>")
	user := flags.String("user", "", "the GitHub user who may read the source")
	src, err := c.parse(ctx, flags, args)
	if err != nil {
		return err
	}
	if *user == "" {
		return xerrors.New("name the user with -user\n" + sourcesUsage)
	}
	id, login, err := c.users.UserByLogin(ctx, *user)
	if err != nil {
		return xerrors.Errorf("find the GitHub user: %w", err)
	}
	if err := c.store.AllowSourceReader(ctx, src.ID, faucet.SourceReader{UserID: id, Login: login, AddedAt: c.now}); err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.stdout, "%s#%d can read %s at %s.\n", login, id, src.Name, c.at(faucet.SourceMCPPath(src.Name)))
	return err
}

// deny finds the user among the readers and not at GitHub, where a reader can
// have another login by now, or none.
func (c sourcesCommand) deny(ctx context.Context, args []string) error {
	flags := c.flags("deny <name> -user <GitHub login>[#<user ID>]")
	user := flags.String("user", "", "the reader to take off, as faucet sources list shows them")
	src, err := c.parse(ctx, flags, args)
	if err != nil {
		return err
	}
	if *user == "" {
		return xerrors.New("name the user with -user\n" + sourcesUsage)
	}
	readers, err := c.store.SourceReaders(ctx, src.ID)
	if err != nil {
		return err
	}
	var found []faucet.SourceReader
	for _, r := range readers {
		if strings.EqualFold(*user, r.Login) || strings.EqualFold(*user, readerName(r)) {
			found = append(found, r)
		}
	}
	switch {
	case len(found) == 0:
		return xerrors.Errorf("%s is no reader of %s: faucet sources list shows the readers, under the login that they had when they were allowed", *user, src.Name)
	case len(found) > 1:
		return xerrors.Errorf("%d readers of %s were allowed as %s: name one with its ID, as faucet sources list shows it", len(found), src.Name, *user)
	}
	_, subscriptions, err := c.store.DenySourceReader(ctx, src.ID, found[0].UserID)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.stdout, "%s can no longer read %s, and %d subscriptions ended.\n", readerName(found[0]), src.Name, subscriptions)
	return err
}

func (c sourcesCommand) list(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return xerrors.New(sourcesUsage)
	}
	keys, err := c.store.SourceKeys(ctx)
	if err != nil {
		return err
	}
	var key []byte
	if len(keys) > 0 {
		key = keys[0].PublicKey
	}
	sources, err := c.store.Sources(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tID\tURL\tSECRET\tREADERS\tCREATED")
	for _, src := range sources {
		secrets, err := c.store.SourceSecrets(ctx, src.ID, c.now)
		if err != nil {
			return err
		}
		readers, err := c.store.SourceReaders(ctx, src.ID)
		if err != nil {
			return err
		}
		names := make([]string, len(readers))
		for i, r := range readers {
			names[i] = readerName(r)
		}
		if len(names) == 0 {
			names = []string{"-"}
		}
		_, _ = fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\n", src.Name, src.ID, c.sourceURL(src), secretState(secrets, key),
			strings.Join(names, ","), src.CreatedAt.UTC().Format(time.RFC3339))
	}
	return w.Flush()
}

func (c sourcesCommand) keys(ctx context.Context, args []string) error {
	flags := c.flags("keys [-use <fingerprint>]")
	use := flags.String("use", "", "the fingerprint of the key to make the current one")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return xerrors.New(sourcesUsage)
	}
	keys, err := c.store.SourceKeys(ctx)
	if err != nil {
		return err
	}
	if *use != "" {
		for _, k := range keys {
			if k.Fingerprint() != *use {
				continue
			}
			if err := c.store.UseSourceKey(ctx, k.PublicKey); err != nil {
				return err
			}
			_, err := fmt.Fprintf(c.stdout, "%s is the current key. faucet sources list shows the secrets that are sealed to another one as unreadable.\n", *use)
			return err
		}
		return xerrors.Errorf("no server has published a key with the fingerprint %q: faucet sources keys lists them", *use)
	}
	w := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "FINGERPRINT\tCURRENT\tFIRST PUBLISHED")
	for i, k := range keys {
		current := "no"
		if i == 0 {
			current = "yes"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", k.Fingerprint(), current, k.PublishedAt.UTC().Format(time.RFC3339))
	}
	return w.Flush()
}

// secretState says whether the server can check what the source signs. A
// secret that was sealed before FAUCET_WEBHOOK_KEY changed opens no more.
func secretState(secrets []faucet.SourceSecret, key []byte) string {
	switch {
	case len(secrets) == 0:
		return "none"
	case !secrets[0].SealedTo(key):
		return "unreadable, rotate it"
	}
	if old := readable(secrets[1:], key); old > 0 {
		return "yes, and " + strconv.Itoa(old) + " before it"
	}
	return "yes"
}

// readable counts the secrets that the server with key can open.
func readable(secrets []faucet.SourceSecret, key []byte) int {
	n := 0
	for _, s := range secrets {
		if s.SealedTo(key) {
			n++
		}
	}
	return n
}

func readerName(r faucet.SourceReader) string {
	return r.Login + "#" + strconv.FormatInt(r.UserID, 10)
}

func (c sourcesCommand) flags(usage string) *flag.FlagSet {
	command, _, _ := strings.Cut(usage, " ")
	flags := flag.NewFlagSet("faucet sources "+command, flag.ContinueOnError)
	flags.SetOutput(c.stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintln(c.stderr, "usage: faucet sources "+usage)
		flags.PrintDefaults()
	}
	return flags
}

// parse reads the name of a source and then the flags, and finds the source.
func (c sourcesCommand) parse(ctx context.Context, flags *flag.FlagSet, args []string) (faucet.Source, error) {
	name := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := flags.Parse(args); err != nil {
		return faucet.Source{}, err
	}
	if name == "" || flags.NArg() != 0 {
		return faucet.Source{}, xerrors.New("name the source before the flags, and nothing after them\n" + sourcesUsage)
	}
	src, err := c.store.SourceByName(ctx, name)
	if xerrors.Is(err, faucet.ErrUnknownSource) {
		return faucet.Source{}, xerrors.Errorf("there is no source named %q", name)
	}
	return src, err
}

func (c sourcesCommand) sourceURL(src faucet.Source) string { return c.at("/webhook/" + src.Name) }

// at is the URL of path on the server.
func (c sourcesCommand) at(path string) string {
	if c.publicURL == nil {
		return "<public URL>" + path
	}
	return c.publicURL.String() + path
}

func (c sourcesCommand) key(ctx context.Context) ([]byte, error) {
	keys, err := c.store.SourceKeys(ctx)
	switch {
	case err != nil:
		return nil, err
	case len(keys) == 0:
		return nil, xerrors.Errorf("the server cannot read a secret yet: set %s on it and start it once", envWebhookKey)
	}
	return keys[0].PublicKey, nil
}

func (c sourcesCommand) setSecret(ctx context.Context, key []byte, src faucet.Source, secret string, keep time.Duration) error {
	sealed, err := faucet.SealSourceSecret(key, src.ID, secret)
	if err != nil {
		return err
	}
	return c.store.SetSourceSecret(ctx, src.ID, sealed, c.now, keep)
}

// readSecret reads one line of standard input, without an echo when that is a
// terminal. It returns when ctx ends, because an interrupt ends ctx and not
// the process, and it then gives the terminal its echo back.
func (c sourcesCommand) readSecret(ctx context.Context, prompt string) (string, error) {
	read := func() ([]byte, error) {
		line, err := bufio.NewReader(io.LimitReader(c.stdin, maxSecretInput)).ReadBytes('\n')
		if xerrors.Is(err, io.EOF) {
			err = nil
		}
		return line, err
	}
	restore := func() {}
	if f, ok := c.stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fd := int(f.Fd())
		state, err := term.GetState(fd)
		if err != nil {
			return "", xerrors.Errorf("read the state of the terminal: %w", err)
		}
		restore = func() { _ = term.Restore(fd, state) }
		read = func() ([]byte, error) { return term.ReadPassword(fd) }
		if _, err := fmt.Fprint(c.stderr, prompt); err != nil {
			return "", err
		}
		defer func() { _, _ = fmt.Fprintln(c.stderr) }()
	}
	type result struct {
		line []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		line, err := read()
		done <- result{line, err}
	}()
	select {
	case <-ctx.Done():
		restore()
		return "", ctx.Err()
	case r := <-done:
		if r.err != nil {
			return "", xerrors.Errorf("read the secret: %w", r.err)
		}
		return strings.TrimSpace(string(r.line)), nil
	}
}

// publishSourceKey gives the operator's commands the key that they seal the
// secrets of sources to. A server whose key is not the current one serves on
// and says so, because it cannot open the secrets set since.
func publishSourceKey(ctx context.Context, key faucet.WebhookKey, store faucet.SourceStore, now time.Time, logger slog.Logger) error {
	public, err := key.SourcePublicKey()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, dbSetupTimeout)
	defer cancel()
	before, err := store.SourceKeys(ctx)
	switch {
	case err != nil:
		return err
	case len(before) > 0 && bytes.Equal(before[0].PublicKey, public):
		return nil
	}
	if err := store.PublishSourceKey(ctx, public, now); err != nil {
		return err
	}
	keys, err := store.SourceKeys(ctx)
	switch own := (faucet.SourceKey{PublicKey: public}).Fingerprint(); {
	case err != nil:
		return err
	case len(keys) == 0 || !bytes.Equal(keys[0].PublicKey, public):
		logger.Warn(ctx, "the secrets of webhook sources are sealed to the "+envWebhookKey+" of another server, so this one cannot open them. If this one has the right key, run faucet sources keys -use "+own)
	case len(before) > 0:
		logger.Info(ctx, envWebhookKey+" changed: set the secret of every webhook source again with faucet sources rotate", slog.F("key", own))
	}
	return nil
}

// newSourceReceiver takes the webhooks of sources. Without webhook, the server
// has no key that opens their secrets, and every source answers 503, whether
// there is one of the name or not.
func newSourceReceiver(webhook *faucet.WebhookDeps, store inbound.Store, ingest inbound.Ingester, clock quartz.Clock, logger slog.Logger) (http.Handler, error) {
	if webhook == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "webhook sources are not configured", http.StatusServiceUnavailable)
		}), nil
	}
	receiver, err := inbound.New(inbound.Deps{Store: store, Ingest: ingest, Key: webhook.Key, Clock: clock, Logger: logger})
	if err != nil {
		return nil, xerrors.Errorf("create the receiver of webhook sources: %w", err)
	}
	return receiver, nil
}
