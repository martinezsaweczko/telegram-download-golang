package service

// WaitIdle waits until no background login step is running.
func (s *LoginService) WaitIdle() { s.steps.Wait() }

// HoldsCodeHandle reports whether the service still keeps a code hash.
func (s *LoginService) HoldsCodeHandle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.handle.IsZero()
}
