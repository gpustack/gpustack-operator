//go:build !linux

package sshserver

import "context"

func (s *Server) startOrphanReaper(context.Context) {}
