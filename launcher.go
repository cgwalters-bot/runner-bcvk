package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

const (
	retryMin          = time.Second
	retryMax          = 2 * time.Minute
	sessionTimeout    = 15 * time.Second
	bootPrerequisites = "https://github.com/cgwalters-forge/runner-bcvk/issues/12"
)

// Launcher runs one polling-only listener per scale set.
type Launcher struct {
	cfg *Config
	svc *gitHub
	log *slog.Logger
}

type scaleSet struct {
	l       *Launcher
	name    string
	id      int
	groupID int
}

// Run registers or reuses the configured scale sets and polls with zero
// capacity. It never claims jobs or registers runners.
func (l *Launcher) Run(ctx context.Context) error {
	groupID, allowsPublic, err := l.svc.RunnerGroup(ctx, l.cfg.RunnerGroup)
	if err != nil {
		return err
	}
	if allowsPublic {
		return fmt.Errorf("runner group %q allows public repositories; refusing to start", l.cfg.RunnerGroup)
	}

	type poller struct {
		set     scaleSet
		session *scaleset.MessageSessionClient
	}
	pollers := make([]poller, 0, len(l.cfg.Sizes))
	for _, size := range l.cfg.Sizes {
		s, session, err := l.openScaleSet(ctx, groupID, size)
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionTimeout)
			defer cancel()
			for _, p := range pollers {
				l.closeSession(cleanup, p.session)
			}
			return err
		}
		pollers = append(pollers, poller{s, session})
	}
	var wg sync.WaitGroup
	for _, p := range pollers {
		wg.Go(func() { p.set.listen(ctx, p.session) })
	}
	wg.Wait()
	return nil
}

func (l *Launcher) openScaleSet(ctx context.Context, groupID int, size string) (scaleSet, *scaleset.MessageSessionClient, error) {
	name := l.cfg.ScaleSetName(size)
	found, err := l.svc.GetRunnerScaleSet(ctx, groupID, name)
	if err != nil {
		return scaleSet{}, nil, fmt.Errorf("looking up scale set %s: %w", name, err)
	}
	if found == nil {
		found, err = l.svc.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name:          name,
			RunnerGroupID: groupID,
			Labels:        []scaleset.Label{{Name: name}},
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return scaleSet{}, nil, fmt.Errorf("creating scale set %s: %w", name, err)
		}
		l.log.Info("created scale set", "name", name, "id", found.ID)
	}
	if found.RunnerGroupID != groupID {
		return scaleSet{}, nil, fmt.Errorf("scale set %s belongs to runner group %d, expected %d", name, found.RunnerGroupID, groupID)
	}
	session, err := l.svc.MessageSessionClient(ctx, found.ID, l.cfg.Prefix)
	if err != nil {
		return scaleSet{}, nil, fmt.Errorf("scale set %s: opening a message session: %w", name, err)
	}
	return scaleSet{l: l, name: name, id: found.ID, groupID: groupID}, session, nil
}

// After failure, restart just this listener, backing off up to retryMax.
func (s scaleSet) listen(ctx context.Context, session *scaleset.MessageSessionClient) {
	l := s.l
	delay := retryMin
	for {
		started := time.Now()
		err := s.poll(ctx, session)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > retryMax {
			delay = retryMin
		}
		for {
			l.log.Error("listener failed, restarting it", "scale_set", s.name, "error", err, "after", delay)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(2*delay, retryMax)
			session, err = s.reconnect(ctx)
			if err == nil {
				break
			}
		}
	}
}

func (s scaleSet) reconnect(ctx context.Context) (*scaleset.MessageSessionClient, error) {
	l := s.l
	current, err := l.svc.GetRunnerScaleSetByID(ctx, s.id)
	if err != nil {
		return nil, fmt.Errorf("looking up scale set %s for reconnect: %w", s.name, err)
	}
	if current == nil || current.ID != s.id || current.RunnerGroupID != s.groupID {
		return nil, fmt.Errorf("could not confirm scale set %s still belongs to runner group %d", s.name, s.groupID)
	}
	if err := s.checkPrivacy(ctx); err != nil {
		return nil, err
	}
	session, err := l.svc.MessageSessionClient(ctx, s.id, l.cfg.Prefix)
	if err != nil {
		return nil, fmt.Errorf("opening a message session: %w", err)
	}
	return session, nil
}

func (s scaleSet) poll(ctx context.Context, session *scaleset.MessageSessionClient) error {
	l := s.l
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionTimeout)
		defer cancel()
		l.closeSession(cleanup, session)
	}()
	var log *slog.Logger
	if l.log.Enabled(ctx, slog.LevelDebug) {
		log = l.log.With("scale_set", s.name)
	}
	lis, err := listener.New(boundedAck{session}, listener.Config{ScaleSetID: s.id, Logger: log})
	if err != nil {
		return err
	}
	l.log.Info("polling started at zero capacity", "scale_set", s.name, "boot_prerequisites", bootPrerequisites)
	return lis.Run(ctx, s)
}

// The SDK detaches message acknowledgements from listener cancellation.
// Bound the detached request so it can't hold up shutdown indefinitely.
type boundedAck struct{ *scaleset.MessageSessionClient }

func (s boundedAck) DeleteMessage(ctx context.Context, id int) error {
	ctx, cancel := context.WithTimeout(ctx, sessionTimeout)
	defer cancel()
	return s.MessageSessionClient.DeleteMessage(ctx, id)
}

func (l *Launcher) closeSession(ctx context.Context, session *scaleset.MessageSessionClient) {
	if err := session.Close(ctx); err != nil && ctx.Err() == nil {
		l.log.Warn("closing the message session", "error", err)
	}
}

func (s scaleSet) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg == nil || msg.MessageID == listener.InitialMessageID {
		return nil
	}
	// The listener acknowledges every actual batch after Scale succeeds,
	// even when the SDK didn't recognize its events. Verify all of them.
	return s.checkPrivacy(ctx)
}

func (s scaleSet) checkPrivacy(ctx context.Context) error {
	l := s.l
	// Check the group used to register this scale set, not its current name.
	public, err := l.svc.RunnerGroupAllowsPublic(ctx, s.groupID)
	if err != nil {
		return fmt.Errorf("confirming privacy of runner group %q (ID %d): %w", l.cfg.RunnerGroup, s.groupID, err)
	}
	if public {
		return fmt.Errorf("runner group %q (ID %d) allows public repositories", l.cfg.RunnerGroup, s.groupID)
	}
	return nil
}
