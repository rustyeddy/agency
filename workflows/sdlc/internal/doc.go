// Package internal holds the durable workflows behind package sdlc: the
// admission of a run, its rounds, the validation of a candidate, the
// publication of its branch and pull request, review, revision, merge and the
// local work after it. Each stage has its own definition, saved data and host.
// The hosts do the git, GitHub and model work.
package internal
