//go:build !unix

package archive

func (s *Store) lockArchive() (func(), error) {
	return func() {}, nil
}
