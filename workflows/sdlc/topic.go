package sdlc

// The first publication of a run's topic branch, after its approval. The host
// does the work.

import "github.com/rustyeddy/agency/workflows/sdlc/internal/publication"

type (
	// TopicConfig describes one publication of a topic branch.
	TopicConfig = publication.Config
	// Topic is one open publication.
	Topic = publication.Workflow
	// TopicRequest is the publication as the operator approved it.
	TopicRequest = publication.Request
	// TopicHost does the work of a publication.
	TopicHost = publication.Host
	// TopicOutcome is how a publication ended.
	TopicOutcome = publication.Outcome
)

// TopicPublished is the state of a verified topic branch.
const TopicPublished = publication.Published

// OpenTopic opens a publication, saving its request if the store has none. It
// calls no host and writes nothing to GitHub.
func OpenTopic(cfg TopicConfig) (*Topic, error) { return publication.Open(cfg) }
