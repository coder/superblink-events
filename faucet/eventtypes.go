package faucet

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// family is the events of one GitHub webhook event. Its actions, and the
// stored type of each, come from the keys of rules that start with its GitHub
// event, so rules stays the one list of what faucet stores.
type family struct {
	name        string
	githubEvent string
	description string
	// noHeadSHA is set when GitHub's payload names no head commit, so no event
	// of the family has a head_sha and a sha filter could never match one.
	noHeadSHA bool
	noPRs     bool
	filters   []string
	// properties are the payload properties of the family's data, written as
	// a JSON object.
	properties string
	// author names the data field of the account whose author_association the
	// data carries. It is empty when the data carries none.
	author string
	// actions are GitHub's action words in sorted order, and types holds the
	// stored type of each. Both are filled from rules.
	actions []string
	types   []string
}

// legacyName is a stored type that events/list offers under its own name, as
// it did before families. SEP-3415 asks that the schemas of a name change only
// by addition, so it keeps the fields it always required.
type legacyName struct {
	name             string
	description      string
	required         []string
	frozenProperties string
}

// catalogEntry is one name that events/list offers.
type catalogEntry struct {
	name        string
	description string
	family      *family
	// legacy is set for a name that is one stored type.
	legacy        bool
	filters       []string
	inputSchema   json.RawMessage
	payloadSchema json.RawMessage
	input         *jsonschema.Resolved
	// endInput is the arguments schema that events/unsubscribe reads.
	endInput *jsonschema.Resolved
}

// storedType is what the registry knows of one value of Event.Type.
type storedType struct {
	family *family
	action string
}

var families = []*family{
	{
		name:        "ci.runs",
		githubEvent: "workflow_run",
		description: "GitHub Actions workflow runs. Each run attempt has its own events.",
		filters:     []string{"head_branch", "conclusion"},
		properties: `{
    "run_id": {"type": "integer"},
    "name": {"type": "string", "description": "The workflow name."},
    "status": {"type": "string", "description": "For example queued, in_progress or completed."},
    "conclusion": {"type": ["string", "null"], "description": "For example success, failure or timed_out. Null until the run completes."},
    "head_branch": {"type": "string"},
    "trigger_event": {"type": "string", "description": "The GitHub event that started the run, for example push or pull_request."},
    "from_fork": {"type": "boolean", "description": "True when the run is for a branch of another repository, a fork, such as the head of a pull request from a fork. head_branch then names a branch of the fork, and a head_branch filter never matches the event."},
    "html_url": {"type": "string"},
    "run_attempt": {"type": "integer"},
    "workflow_id": {"type": "integer"},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."}
}`,
	},
	{
		name:        "ci.jobs",
		githubEvent: "workflow_job",
		description: "Jobs of GitHub Actions workflow runs. GitHub names no pull request in these events, so filter by sha and not by pr.",
		noPRs:       true,
		filters:     []string{"conclusion"},
		properties: `{
    "job_id": {"type": "integer"},
    "run_id": {"type": "integer"},
    "run_attempt": {"type": "integer"},
    "name": {"type": "string", "description": "The job name."},
    "workflow_name": {"type": ["string", "null"]},
    "status": {"type": "string", "description": "For example queued, waiting, in_progress or completed."},
    "conclusion": {"type": ["string", "null"], "description": "For example success, failure or skipped. Null until the job completes."},
    "head_branch": {"type": ["string", "null"]},
    "runner_name": {"type": ["string", "null"]},
    "labels": {"type": "array", "items": {"type": "string"}, "description": "The runner labels that the job asks for."},
    "html_url": {"type": "string"},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."}
}`,
	},
	{
		name:        "ci.checks",
		githubEvent: "check_run",
		description: "Check runs on a commit, from GitHub Actions or another app.",
		filters:     []string{"conclusion"},
		properties: `{
    "check_run_id": {"type": "integer"},
    "name": {"type": "string", "description": "The check name."},
    "status": {"type": "string", "description": "For example queued, in_progress or completed."},
    "conclusion": {"type": ["string", "null"], "description": "For example success, failure or timed_out. Null until the check completes."},
    "html_url": {"type": "string"},
    "app_slug": {"type": "string", "description": "The app that ran the check."},
    "check_suite_id": {"type": "integer"},
    "head_branch": {"type": ["string", "null"], "description": "The branch of the check suite. Null for a push to a fork."},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."}
}`,
	},
	{
		name:        "ci.suites",
		githubEvent: "check_suite",
		description: "Check suites on a commit. A suite holds the check runs of one app, and it completes when they all have.",
		filters:     []string{"conclusion"},
		properties: `{
    "check_suite_id": {"type": "integer"},
    "status": {"type": ["string", "null"]},
    "conclusion": {"type": ["string", "null"], "description": "For example success, failure or timed_out."},
    "head_branch": {"type": ["string", "null"], "description": "Null for a push to a fork."},
    "app_slug": {"type": "string", "description": "The app whose check runs the suite holds."},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."}
}`,
	},
	{
		name:        "ci.statuses",
		githubEvent: "status",
		description: "Commit statuses, which CI services and apps set on a commit. The action is the state: pending, success, failure or error. GitHub names no pull request in these events, so filter by sha and not by pr.",
		noPRs:       true,
		properties: `{
    "state": {"type": "string", "description": "pending, success, failure or error, the same as action."},
    "context": {"type": "string", "description": "The label that tells this status from those of other systems, for example default."},
    "target_url": {"type": ["string", "null"], "description": "The link that GitHub shows with the status."},
    "branches": {"type": "array", "items": {"type": "string"}, "description": "Up to 10 branches that hold the commit. It need not be their head."},
    "html_url": {"type": "string", "description": "The commit page."},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."}
}`,
	},
	{
		name:        "pr.activity",
		author:      "author_login",
		githubEvent: "pull_request",
		description: "Pull requests: every action of GitHub's pull_request event, for example opened, synchronize, labeled or closed.",
		filters:     []string{"base_branch", "head_branch", "author_association"},
		properties: `{
    "merged": {"type": "boolean"},
    "merge_commit_sha": {"type": ["string", "null"], "description": "The merge commit, in closed events only. When the pull request closed unmerged it is the test-merge commit of GitHub or null, so it does not mean the pull request merged. Read merged."},
    "html_url": {"type": "string"},
    "title": {"type": "string"},
    "state": {"type": "string", "description": "open or closed."},
    "draft": {"type": "boolean"},
    "base_branch": {"type": "string", "description": "The branch that the pull request merges into."},
    "head_branch": {"type": "string", "description": "The branch that holds the changes."},
    "from_fork": {"type": "boolean", "description": "True when head_branch is a branch of another repository, a fork, or of a fork that was deleted. A head_branch filter never matches the event then."},
    "author_login": {"type": "string", "description": "The login of the account that opened the pull request, as GitHub authenticated it, and not a commit author. A bot's login ends in [bot]."},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."},
    "before": {"type": "string", "description": "In synchronize events, the head commit before the push."},
    "after": {"type": "string", "description": "In synchronize events, the head commit after the push."},
    "label_name": {"type": "string", "description": "In labeled and unlabeled events, the label."},
    "assignee_login": {"type": "string", "description": "In assigned and unassigned events, the account."},
    "requested_reviewer_login": {"type": "string", "description": "In review_requested and review_request_removed events for a user, the user."},
    "requested_team_slug": {"type": "string", "description": "In review_requested and review_request_removed events for a team, the team."},
    "milestone_title": {"type": "string", "description": "In milestoned and demilestoned events, the milestone."}
}`,
	},
	{
		name:        "pr.reviews",
		author:      "user_login",
		githubEvent: "pull_request_review",
		description: "Reviews on a pull request that were submitted, edited or dismissed.",
		filters:     []string{"author_association"},
		properties: `{
    "review_id": {"type": "integer"},
    "state": {"type": "string", "description": "The review state, for example approved, changes_requested, commented or dismissed. On a public repository any GitHub account can submit approved."},
    "user_login": {"type": "string", "description": "The author of the review."},
    "html_url": {"type": "string"},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."}
}`,
	},
	{
		name:        "pr.comments",
		author:      "user_login",
		githubEvent: "issue_comment",
		description: "Comments in the conversation of a pull request that were created, edited or deleted. GitHub names no head commit in these events, so filter by pr and not by sha.",
		noHeadSHA:   true,
		filters:     []string{"author_association"},
		properties: `{
    "comment_id": {"type": "integer"},
    "user_login": {"type": "string", "description": "The author of the comment."},
    "html_url": {"type": "string"},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."}
}`,
	},
	{
		name:        "pr.review_comments",
		author:      "user_login",
		githubEvent: "pull_request_review_comment",
		description: "Comments on the diff of a pull request that were created, edited or deleted. Each belongs to a review.",
		filters:     []string{"author_association"},
		properties: `{
    "comment_id": {"type": "integer"},
    "review_id": {"type": "integer", "description": "The review that the comment belongs to."},
    "user_login": {"type": "string", "description": "The author of the comment."},
    "html_url": {"type": "string"},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."}
}`,
	},
	{
		name:        "pr.review_threads",
		author:      "user_login",
		githubEvent: "pull_request_review_thread",
		description: "Threads of review comments on a pull request that were resolved or unresolved.",
		filters:     []string{"author_association"},
		properties: `{
    "thread_node_id": {"type": "string", "description": "The GraphQL node ID of the thread, its only ID in the payload."},
    "comment_ids": {"type": "array", "items": {"type": "integer"}, "description": "The review comments in the thread."},
    "user_login": {"type": "string", "description": "The author of the comment that started the thread."},
    "html_url": {"type": "string", "description": "The comment that started the thread."},
    "sender_login": {"type": "string", "description": "The account that made the change."},
    "sender_id": {"type": "integer", "description": "The GitHub user ID of sender_login."}
}`,
	},
}

func (f *family) identityFilters() []string {
	filters := []string{"sender_login", "sender_id"}
	if f.author != "" {
		filters = append(filters, "author_login", "author_id", "author_member_of", "sender_member_of")
	}
	return filters
}

// Reviews, comments and threads have always stored their author's login as user_login.
func (f *family) filterField(name string) string {
	if name == "author_login" && f != nil {
		return f.author
	}
	return name
}

type fieldFilter struct {
	// A membership filter matches a private observation, never a payload field.
	membership  bool
	name        string
	description string
	// requireFalse names a boolean data field that must be false for an event
	// to pass, as well. An event without the field does not pass.
	requireFalse string
	// values, when set, are the only values that the filter takes, so a value
	// that the field never holds is refused instead of matching nothing.
	values []string
	// pattern, when set, is the JSON Schema pattern that each value must
	// match, for the same reason.
	pattern string
	// foldCase is set for a field whose values GitHub compares without regard
	// to case, such as a login. The filter matches the field in any case.
	foldCase bool
}

var fieldFilters = []fieldFilter{
	{
		name: "author_member_of", membership: true, pattern: orgLoginPattern, foldCase: true,
		description: "Only PR events whose original author belonged to the repository's organization at the last sync before ingestion. Name the configured organization. Requires a separate service membership grant.",
	},
	{
		name: "sender_member_of", membership: true, pattern: orgLoginPattern, foldCase: true,
		description: "Only PR events whose sender belonged to the repository's organization at the last sync before ingestion. Name the configured organization. Requires a separate service membership grant.",
	},
	{name: "base_branch", description: "Only events whose base_branch, the branch that the pull request merges into, is one of these."},
	{
		name:         "head_branch",
		description:  "Only events whose head_branch is one of these branches of this repository. A branch of a fork never matches, so main is this repository's main.",
		requireFalse: "from_fork",
	},
	{name: "conclusion", description: "Only events whose conclusion is one of these, for example failure or timed_out. An event whose conclusion is null, one that has not completed, never matches."},
	{
		name:        "author_association",
		description: "Only events whose author_association is one of these. It cuts noise from accounts that have no tie to the repository, and it is not a permission check. An event stored before the field existed has no value, so it never matches.",
		values:      authorAssociations,
	},
	{
		name:        "author_login",
		description: "Only events whose original author has one of these logins, ignoring case. The author opened the pull request, wrote the review or comment, or started the thread. This is not a commit author. A bot's login ends in [bot].",
		pattern:     loginPattern,
		foldCase:    true,
	},
	{
		name:        "author_id",
		description: "Only events whose original author has one of these GitHub user IDs, written as positive decimal strings.",
		pattern:     accountIDPattern,
	},
	{
		name:        "sender_login",
		description: "Only changes made by these GitHub accounts, ignoring case. The sender can differ from the author. A bot's login ends in [bot].",
		pattern:     loginPattern,
		foldCase:    true,
	},
	{
		name:        "sender_id",
		description: "Only changes made by accounts with one of these GitHub user IDs, written as positive decimal strings.",
		pattern:     accountIDPattern,
	},
}

const orgLoginPattern = `^[A-Za-z0-9][A-Za-z0-9_-]{0,38}$`

const accountIDPattern = `^[1-9][0-9]{0,18}$`

// loginPattern is the form of a GitHub login: that of an owner, and the [bot]
// that ends the login of an app's bot, in any case as the rest of a login is
// matched. It is looser than the rule GitHub
// documents for a new username, so that no login GitHub gave, such as an old
// one or one of an enterprise's managed users, is refused.
const loginPattern = `^[A-Za-z0-9][A-Za-z0-9_-]{0,38}(\[[Bb][Oo][Tt]\])?$`

// authorAssociations are the values of author_association that GitHub
// documents: the author-association schema of its REST API description
// (github/rest-api-description), which webhooks send as they are.
var authorAssociations = []string{"COLLABORATOR", "CONTRIBUTOR", "FIRST_TIMER", "FIRST_TIME_CONTRIBUTOR", "MANNEQUIN", "MEMBER", "NONE", "OWNER"}

// authorAssociationProperty is the payload property author_association of a
// family whose data names the author in the field author.
func authorAssociationProperty(author string) map[string]any {
	return map[string]any{
		"type": "string",
		"description": "How GitHub related " + author + " to the repository when it sent the event: " + strings.Join(authorAssociations, ", ") + ". " +
			"A hint, not a permission. On a public repository any GitHub account can review, approved included, or comment. " +
			"A member of the organization whose membership is private can show as CONTRIBUTOR or COLLABORATOR. " +
			"An approval counts toward branch protection only from an account with write access. " +
			"Check GitHub before you act on it: the reviewDecision of the pull request, or the collaborator permission API.",
	}
}

type membershipArguments struct {
	AuthorMemberOf []string `json:"author_member_of,omitempty"`
	SenderMemberOf []string `json:"sender_member_of,omitempty"`
}

type fieldArguments struct {
	BaseBranch        []string `json:"base_branch,omitempty"`
	HeadBranch        []string `json:"head_branch,omitempty"`
	Conclusion        []string `json:"conclusion,omitempty"`
	AuthorAssociation []string `json:"author_association,omitempty"`
	AuthorLogin       []string `json:"author_login,omitempty"`
	AuthorID          []string `json:"author_id,omitempty"`
	SenderLogin       []string `json:"sender_login,omitempty"`
	SenderID          []string `json:"sender_id,omitempty"`
}

func (a *fieldArguments) lists() map[string]*[]string {
	return map[string]*[]string{
		"base_branch": &a.BaseBranch, "head_branch": &a.HeadBranch, "conclusion": &a.Conclusion,
		"author_association": &a.AuthorAssociation, "author_login": &a.AuthorLogin, "author_id": &a.AuthorID,
		"sender_login": &a.SenderLogin, "sender_id": &a.SenderID,
	}
}

func (a fieldArguments) byName() map[string][]string {
	values := map[string][]string{}
	for name, list := range a.lists() {
		values[name] = *list
	}
	return values
}

// canonical is a with each list sorted and without repeats, and in lower case
// for a filter that folds case, so arguments that ask for the same events are
// spelled the same.
func (a fieldArguments) canonical() fieldArguments {
	lists := a.lists()
	for _, f := range fieldFilters {
		if f.membership {
			continue
		}
		values := *lists[f.name]
		if f.foldCase {
			values = lowerCase(values)
		}
		*lists[f.name] = sortedSet(values)
	}
	return a
}

func lowerCase(values []string) []string {
	lower := make([]string, len(values))
	for i, v := range values {
		lower[i] = strings.ToLower(v)
	}
	return lower
}

// fieldFilters is the store's form of the arguments. typesOf gives the stored
// types that the filter of a name narrows.
func (a fieldArguments) fieldFilters(typesOf func(name string) []string) []FieldFilter {
	var out []FieldFilter
	values := a.canonical().byName()
	for _, f := range fieldFilters {
		if len(values[f.name]) == 0 {
			continue
		}
		types := typesOf(f.name)
		byField := map[string][]string{}
		for _, t := range types {
			field := storedTypes[t].family.filterField(f.name)
			byField[field] = append(byField[field], t)
		}
		for _, field := range slices.Sorted(maps.Keys(byField)) {
			out = append(out, FieldFilter{Field: field, Values: values[f.name], Types: byField[field], IgnoreCase: f.foldCase})
		}
		if f.requireFalse != "" {
			out = append(out, FieldFilter{Field: f.requireFalse, Values: []string{"false"}, Types: types})
		}
	}
	return out
}

func sortedSet(values []string) []string {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

var legacyNames = []legacyName{
	{
		name:             "ci.check_completed",
		description:      "A check run finished on a commit, from GitHub Actions or another app.",
		required:         []string{"check_run_id", "name", "conclusion", "html_url", "app_slug"},
		frozenProperties: `{"conclusion": {"type": "string", "description": "For example success, failure or timed_out."}}`,
	},
	{
		name:             "ci.run_completed",
		description:      "A GitHub Actions workflow run finished. It fires once per run attempt.",
		required:         []string{"run_id", "name", "conclusion", "head_branch", "html_url", "run_attempt"},
		frozenProperties: `{"conclusion": {"type": "string", "description": "For example success, failure or timed_out."}}`,
	},
	{
		name:        "pr.closed",
		description: "A pull request was closed, merged or not.",
		required:    []string{"merged", "merge_commit_sha", "html_url"},
	},
	{
		name:        "pr.comment_created",
		description: "A comment was posted in the conversation of a pull request. GitHub names no head commit in this event, so filter by pr and not by sha.",
		required:    []string{"comment_id", "user_login", "html_url"},
	},
	{
		name:        "pr.review_submitted",
		description: "A review was submitted on a pull request.",
		required:    []string{"review_id", "state", "user_login", "html_url"},
	},
}

var (
	storedTypes = map[string]storedType{}
	catalog     []*catalogEntry
)

// A read compares each event that it scans with each item of a list argument,
// so maxListItems bounds that work.
const maxListItems = 100

// withinLimits reports whether every list of a holds at most maxListItems,
// as the inputSchema holds a list argument to. A subscription stored before
// the limit can hold more.
func (a eventArguments) withinLimits() bool {
	if len(a.Repos) > maxListItems || len(a.Actions) > maxListItems {
		return false
	}
	for _, list := range a.lists() {
		if len(*list) > maxListItems {
			return false
		}
	}
	return true
}

var (
	repoArgument  = map[string]any{"type": "string", "description": "The repository, written owner/name. Name one of repo, owner and all."}
	ownerArgument = map[string]any{"type": "string", "description": "Every repository of this owner, a GitHub user or organization login. For service clients whose grants cover the owner."}
	allArgument   = map[string]any{"type": "boolean", "const": true, "description": "Every repository that Superblink Events receives events from. For service clients granted all."}
	reposArgument = map[string]any{
		"type": "array", "minItems": 1, "maxItems": maxListItems, "items": map[string]any{"type": "string"},
		"description": "With owner or all, only the events of these repositories, each written owner/name.",
	}
	prArgument  = map[string]any{"type": "integer", "minimum": 1, "maximum": math.MaxInt32, "description": "Only events that mention this pull request number."}
	shaArgument = map[string]any{"type": "string", "pattern": "^[0-9A-Fa-f]{40}$", "description": "Only events for this 40 character head commit SHA."}

	prsProperty     = map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Pull request numbers the event mentions."}
	headSHAProperty = map[string]any{"type": "string", "description": "The head commit SHA. Absent when the event has none."}
)

// argumentsSchema is the inputSchema of an event name: the target and the
// filters of the name. It offers pr and sha unless the family's events name
// no pull request or no head commit (no family means both), actions when it
// is given them, and the field filters it is given.
func argumentsSchema(f *family, actions, filters []string) json.RawMessage {
	properties := targetProperties()
	if f == nil || !f.noPRs {
		properties["pr"] = prArgument
	}
	if f == nil || !f.noHeadSHA {
		properties["sha"] = shaArgument
	}
	if len(actions) > 0 {
		properties["actions"] = map[string]any{
			"type":        "array",
			"minItems":    1,
			"maxItems":    maxListItems,
			"items":       map[string]any{"type": "string", "enum": actions},
			"description": "Only events of these GitHub actions. Without it, events of every action.",
		}
	}
	for _, name := range filters {
		filter := lookupFieldFilter(name)
		items := map[string]any{"type": "string"}
		if filter.values != nil {
			items["enum"] = filter.values
		}
		if filter.pattern != "" {
			items["pattern"] = filter.pattern
		}
		properties[name] = map[string]any{
			"type":        "array",
			"minItems":    1,
			"maxItems":    maxListItems,
			"items":       items,
			"description": filter.description,
		}
	}
	return marshalRaw(map[string]any{"type": "object", "properties": properties, "additionalProperties": false})
}

// targetProperties are the properties of an inputSchema that name the target.
// Which of them a call names is checked in Go, so the caller gets an error in
// words.
func targetProperties() map[string]any {
	return map[string]any{"repo": repoArgument, "owner": ownerArgument, "all": allArgument, "repos": reposArgument}
}

func init() {
	byEvent := map[string]*family{}
	for _, f := range families {
		if _, dup := byEvent[f.githubEvent]; dup {
			panic(fmt.Sprintf("two event families read the GitHub event %s", f.githubEvent))
		}
		byEvent[f.githubEvent] = f
	}
	for _, key := range slices.Sorted(maps.Keys(rules)) {
		event, action, _ := strings.Cut(key, ".")
		f, ok := byEvent[event]
		if !ok {
			panic(fmt.Sprintf("rule %s belongs to no event family", key))
		}
		t := rules[key].eventType
		if _, dup := storedTypes[t]; dup {
			panic(fmt.Sprintf("two rules store the type %s", t))
		}
		storedTypes[t] = storedType{family: f, action: action}
		f.actions = append(f.actions, action)
		f.types = append(f.types, t)
	}
	for _, f := range families {
		if len(f.actions) == 0 {
			panic(fmt.Sprintf("event family %s has no action in rules", f.name))
		}
		entry := newFamilyEntry(f)
		for _, name := range entry.filters {
			filter := lookupFieldFilter(name)
			if filter.membership {
				continue
			}
			for _, field := range []string{f.filterField(name), filter.requireFalse} {
				if field != "" && !hasProperty(f, field) {
					panic(fmt.Sprintf("event family %s offers the filter %s, and its data has no %s", f.name, name, field))
				}
			}
		}
		catalog = append(catalog, entry)
	}
	for _, l := range legacyNames {
		t, ok := storedTypes[l.name]
		if !ok {
			panic(fmt.Sprintf("legacy event name %s is not a stored type", l.name))
		}
		catalog = append(catalog, newLegacyEntry(l, t))
	}
	names := catalogNames()
	if len(slices.Compact(slices.Sorted(slices.Values(names)))) != len(names) {
		panic(fmt.Sprintf("the event catalog repeats a name: %v", names))
	}
}

func newFamilyEntry(f *family) *catalogEntry {
	filters := slices.Concat(f.filters, f.identityFilters())
	input := argumentsSchema(f, f.actions, filters)
	resolved := mustResolve(string(input))
	return &catalogEntry{
		name:          f.name,
		description:   f.description,
		family:        f,
		filters:       filters,
		inputSchema:   input,
		payloadSchema: payloadSchemaOf(f, f.types, f.actions, []string{"prs", "event", "action"}, ""),
		input:         resolved,
		endInput:      resolved,
	}
}

func newLegacyEntry(l legacyName, t storedType) *catalogEntry {
	filters := t.family.identityFilters()
	input := argumentsSchema(t.family, nil, filters)
	resolved := mustResolve(string(input))
	endInput := resolved
	if t.family.noHeadSHA {
		// Old pr.comment_created subscriptions could name a sha. They can still end.
		endInput = mustResolve(string(argumentsSchema(nil, nil, filters)))
	}
	return &catalogEntry{
		name:          l.name,
		description:   l.description,
		family:        t.family,
		legacy:        true,
		filters:       filters,
		inputSchema:   input,
		payloadSchema: payloadSchemaOf(t.family, []string{l.name}, []string{t.action}, append([]string{"prs"}, l.required...), l.frozenProperties),
		input:         resolved,
		endInput:      endInput,
	}
}

func payloadSchemaOf(f *family, types, actions, required []string, frozenProperties string) json.RawMessage {
	properties := map[string]any{
		"prs":    prsProperty,
		"event":  map[string]any{"type": "string", "enum": types, "description": "The exact event type, for example pr.closed."},
		"action": map[string]any{"type": "string", "enum": actions, "description": "The action of the GitHub webhook, for example closed."},
	}
	if !f.noHeadSHA {
		properties["head_sha"] = headSHAProperty
	}
	for name, property := range ownProperties(f) {
		properties[name] = property
	}
	var frozen map[string]json.RawMessage
	if err := json.Unmarshal([]byte(cmp.Or(frozenProperties, "{}")), &frozen); err != nil {
		panic(fmt.Sprintf("payload properties of %s: %v", f.name, err))
	}
	for name, property := range frozen {
		properties[name] = property
	}
	schema := marshalRaw(map[string]any{"type": "object", "properties": properties, "required": required})
	mustResolve(string(schema))
	return schema
}

// types returns the stored types that the entry matches. A legacy name matches
// its own type. A family matches the types of the given actions that are its
// own, and every type of it when none of them is.
func (e *catalogEntry) types(actions []string) []string {
	if e.legacy {
		return []string{e.name}
	}
	var types []string
	for i, action := range e.family.actions {
		if slices.Contains(actions, action) {
			types = append(types, e.family.types[i])
		}
	}
	if types == nil {
		return slices.Clone(e.family.types)
	}
	return types
}

func (e *catalogEntry) hasAction(action string) bool {
	return !e.legacy && slices.Contains(e.family.actions, action)
}

func (e *catalogEntry) offers(filter string) bool {
	return slices.Contains(e.filters, filter)
}

func namesOffering(filter string) []string {
	var names []string
	for _, e := range catalog {
		if e.offers(filter) {
			names = append(names, e.name)
		}
	}
	return names
}

func catalogNames() []string {
	names := make([]string, len(catalog))
	for i, e := range catalog {
		names[i] = e.name
	}
	return names
}

// EventName is one name that events/list offers: a family, or an exact type
// that a family stores.
type EventName struct {
	Name string
	// Family is the family of the name, and equals Name for a family.
	Family string
	// GitHubEvent is the GitHub webhook event that the family reads.
	GitHubEvent string
	// Exact is true for a name that is one stored type.
	Exact bool
	// Actions are the GitHub actions whose events the name matches. For a
	// status they are its states.
	Actions []string
	// Filters are the field filters that the name offers.
	Filters []string
}

// EventNames returns every name that events/list offers, in its order: the
// families, then the exact types. It is a copy, for hosts and generated docs.
func EventNames() []EventName {
	names := make([]EventName, len(catalog))
	for i, e := range catalog {
		name := EventName{Name: e.name, Family: e.family.name, GitHubEvent: e.family.githubEvent, Exact: e.legacy}
		if e.legacy {
			name.Actions = []string{storedTypes[e.name].action}
		} else {
			name.Actions = slices.Clone(e.family.actions)
		}
		name.Filters = slices.Clone(e.filters)
		names[i] = name
	}
	return names
}

type eventArguments struct {
	targetArguments
	SHA     string   `json:"sha,omitempty"`
	PR      int32    `json:"pr,omitempty"`
	Actions []string `json:"actions,omitempty"`
	fieldArguments
}

type pollArguments struct {
	eventArguments
	membershipArguments
}

// Stored arguments carry a bound organization ID, never a caller-supplied login.
type storedArguments struct {
	eventArguments
	Membership *MembershipFilter `json:"membership,omitempty"`
}

func lookupFieldFilter(name string) fieldFilter {
	i := slices.IndexFunc(fieldFilters, func(f fieldFilter) bool { return f.name == name })
	if i < 0 {
		panic(fmt.Sprintf("no field filter is named %s", name))
	}
	return fieldFilters[i]
}

func hasProperty(f *family, name string) bool {
	_, ok := ownProperties(f)[name]
	return ok
}

// ownProperties are the payload properties of the family's data: those that
// it writes and, when its data names an author, author_id and author_association.
func ownProperties(f *family) map[string]any {
	var own map[string]json.RawMessage
	if err := json.Unmarshal([]byte(f.properties), &own); err != nil {
		panic(fmt.Sprintf("payload properties of %s: %v", f.name, err))
	}
	properties := make(map[string]any, len(own)+1)
	for name, property := range own {
		properties[name] = property
	}
	if f.author != "" {
		properties["author_association"] = authorAssociationProperty(f.author)
		properties["author_id"] = map[string]any{"type": "integer", "description": "The GitHub user ID of " + f.author + "."}
	}
	return properties
}

func mustResolve(schema string) *jsonschema.Resolved {
	var s jsonschema.Schema
	if err := json.Unmarshal([]byte(schema), &s); err != nil {
		panic(fmt.Sprintf("invalid JSON Schema: %v\n%s", err, schema))
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		panic(fmt.Sprintf("unresolvable JSON Schema: %v\n%s", err, schema))
	}
	return resolved
}

func lookupEntry(name string) (*catalogEntry, bool) {
	i := slices.IndexFunc(catalog, func(e *catalogEntry) bool { return e.name == name })
	if i < 0 {
		return nil, false
	}
	return catalog[i], true
}
