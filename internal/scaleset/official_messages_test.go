package scaleset

import actionsscale "github.com/actions/scaleset"

func jobStarted(runnerName, jobID string) []*actionsscale.JobStarted {
	return []*actionsscale.JobStarted{{RunnerName: runnerName, JobMessageBase: actionsscale.JobMessageBase{JobID: jobID}}}
}

func jobAvailable(requestID int64) []*actionsscale.JobAvailable {
	return []*actionsscale.JobAvailable{{JobMessageBase: actionsscale.JobMessageBase{RunnerRequestID: requestID}}}
}

func (s *fakeOfficialSession) enqueue(messages ...*actionsscale.RunnerScaleSetMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, messages...)
}
