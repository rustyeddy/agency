package sdlc

// The first publication of a run's topic branch, after its approval. The host
// does the work.

import "github.com/rustyeddy/agency/workflows/sdlc/internal"

type (
	// TopicConfig describes one publication of a topic branch.
	TopicConfig = internal.TopicConfig
	// Topic is one open publication.
	Topic = internal.Topic
	// TopicRequest is the publication as the operator approved it.
	TopicRequest = internal.TopicRequest
	// TopicHost does the work of a publication.
	TopicHost = internal.TopicHost
	// TopicOutcome is how a publication ended.
	TopicOutcome = internal.TopicOutcome
)

// TopicPublished is the state of a verified topic branch.
const TopicPublished = internal.TopicPublished

// OpenTopic opens a publication, saving its request if the store has none. It
// calls no host and writes nothing to GitHub.
func OpenTopic(cfg TopicConfig) (*Topic, error) { return internal.OpenTopic(cfg) }
