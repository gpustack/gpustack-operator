package sshserver

import (
	"errors"
	"fmt"
	"io"

	"github.com/pkg/sftp"
)

type stdioReadWriteCloser struct {
	io.Reader
	io.WriteCloser
}

// ServeSFTPStdio serves the SFTP subsystem protocol over in and out rooted at workDir.
func ServeSFTPStdio(workDir string, in io.Reader, out io.WriteCloser) error {
	return ServeSFTP(workDir, stdioReadWriteCloser{Reader: in, WriteCloser: out})
}

// ServeSFTP serves the SFTP subsystem protocol over rwc with the resolved working directory.
func ServeSFTP(workDir string, rwc io.ReadWriteCloser) error {
	opts := []sftp.ServerOption{
		sftp.WithServerWorkingDirectory(ResolveWorkDir(workDir)),
	}
	srv, err := sftp.NewServer(rwc, opts...)
	if err != nil {
		return fmt.Errorf("init sftp server: %w", err)
	}
	defer func() { _ = srv.Close() }()

	if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("serve sftp: %w", err)
	}
	return nil
}
