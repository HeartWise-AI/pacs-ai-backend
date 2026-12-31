//go:build race

package entity

// The race detector makes a test ten times slower: one exam in thirteen, spread over all the values.
const headlineExamStep = 13
