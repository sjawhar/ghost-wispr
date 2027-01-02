//go:build !testhooks

package prtext

type bodyReads struct{}

func (bodyReads) pass() {}

func (bodyReads) span(int) {}
