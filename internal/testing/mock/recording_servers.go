package mock

import (
	"fmt"
	"time"
)

// Calls returns every JSON-RPC message with a method the server received
// behind its outage gate, in order, across its stops, starts and redeploys.
func (s *HTTPServer) Calls() []RecordedCall {
	return s.recorder.recorded()
}

// SetClock makes the server stamp the calls it records with now, the
// scenario clock, instead of the system time.
func (s *HTTPServer) SetClock(now func() time.Time) {
	s.recorder.setClock(now)
}

// SetPrincipalVerifier makes the server check the bearer of every request
// with verify, as a tool server of an organization checks the principal's
// token for its own audience: a bearer that does not verify is answered 401
// before anything sees it, a verified one is recorded as its azp, and a
// request without one passes anonymously.
func (s *HTTPServer) SetPrincipalVerifier(verify PrincipalVerifier) {
	s.recorder.setPrincipalVerifier(verify)
}

// SetReplicaResolver makes the server record which replica of the instance
// each request came from: replicaOf maps the request's remote address to the
// replica's name, "" when it cannot tell.
func (s *HTTPServer) SetReplicaResolver(replicaOf func(remoteAddr string) string) {
	s.recorder.setReplicaResolver(replicaOf)
}

// SetToolFault makes fault answer the next times calls of tool (every call
// until ClearToolFaults when times is zero or less); tool "" covers every
// tool of the server. message is what the fault answers with, a default of
// its kind when "".
func (s *HTTPServer) SetToolFault(tool string, fault Fault, times int, message string) error {
	if tool != "" && !s.mockServer.hasTool(tool) {
		return fmt.Errorf("mock server %s serves no tool %q", s.mockServer.name, tool)
	}
	s.recorder.faults.set(tool, fault, times, message)
	return nil
}

// ClearToolFaults removes the fault of tool, every fault of the server when
// tool is "", and lets the calls a hang holds through to their answers. It
// reports how many faults it removed and how many held calls it released.
func (s *HTTPServer) ClearToolFaults(tool string) (cleared, released int) {
	return s.recorder.faults.clear(tool)
}

// SetToolResponses replaces the responses of tool from the next call on,
// without telling anybody: the tool list does not change.
func (s *HTTPServer) SetToolResponses(tool string, responses []ToolResponse) error {
	return s.mockServer.setToolResponses(tool, responses)
}

// Calls returns every JSON-RPC message with a method the server let through
// its OAuth middleware, in order, across its stops, starts and redeploys. A
// request answered 401 never reached the backend and is not among them
// (Rejections counts those).
func (s *ProtectedMCPServer) Calls() []RecordedCall {
	return s.recorder.recorded()
}

// SetClock makes the server stamp the calls it records with now.
func (s *ProtectedMCPServer) SetClock(now func() time.Time) {
	s.recorder.setClock(now)
}

// SetReplicaResolver makes the server record which replica each request came
// from, see HTTPServer.SetReplicaResolver.
func (s *ProtectedMCPServer) SetReplicaResolver(replicaOf func(remoteAddr string) string) {
	s.recorder.setReplicaResolver(replicaOf)
}

// SetToolFault arms a tool fault, see HTTPServer.SetToolFault.
func (s *ProtectedMCPServer) SetToolFault(tool string, fault Fault, times int, message string) error {
	if tool != "" && !s.hasTool(tool) {
		return fmt.Errorf("mock server %s serves no tool %q", s.config.Name, tool)
	}
	s.recorder.faults.set(tool, fault, times, message)
	return nil
}

// ClearToolFaults removes tool faults, see HTTPServer.ClearToolFaults.
func (s *ProtectedMCPServer) ClearToolFaults(tool string) (cleared, released int) {
	return s.recorder.faults.clear(tool)
}

// SetToolResponses replaces the responses of tool from the next call on, in
// the configuration too, so a Redeploy keeps them; nobody is notified.
func (s *ProtectedMCPServer) SetToolResponses(tool string, responses []ToolResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	handler, ok := s.toolHandlers[tool]
	if !ok {
		return fmt.Errorf("mock server %s serves no tool %q", s.config.Name, tool)
	}
	handler.setResponses(responses)
	for i := range s.config.Tools {
		if s.config.Tools[i].Name == tool {
			s.config.Tools[i].Responses = responses
		}
	}
	return nil
}

// hasTool reports whether the server serves a tool of that name: one it was
// configured with or one added at runtime.
func (s *ProtectedMCPServer) hasTool(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, tool := range s.config.Tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}
