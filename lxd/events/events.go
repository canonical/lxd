package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/cancel"
	"github.com/canonical/lxd/shared/logger"
)

// EventSource indicates the source of an event.
type EventSource uint8

// EventSourceLocal indicates the event was generated locally.
const EventSourceLocal = 0

// EventSourcePull indicates the event was received from an outbound event listener stream.
const EventSourcePull = 1

// EventSourcePush indicates the event was received from an event listener client connected to us.
const EventSourcePush = 2

// InjectFunc is used to inject an event received by a listener into the local events dispatcher.
type InjectFunc func(event api.Event, eventSource EventSource)

// NotifyFunc is called when an event is dispatched.
type NotifyFunc func(event api.Event)

// Server represents an instance of an event server.
type Server struct {
	serverCommon

	listeners         map[string]*Listener
	notify            NotifyFunc
	location          string
	clusterIdentifier string

	// logger is a [logger.Logger] that can be used while an event is being processed.
	// This is necessary because the global [logger.Logger] is configured with a hook that will send logging events to the server.
	// If the global logger is used while the Server is locked, the Server goes into deadlock. This logger should be used instead.
	logger logger.Logger
}

// NewServer returns a new event server.
// The event server logger mirrors the global logger's syslog configuration but
// omits the events hook to prevent recursive event emission during broadcast.
func NewServer(debug bool, verbose bool, notify NotifyFunc) (*Server, error) {
	eventServerLogger, err := logger.New("", logger.GetSyslogName(), verbose, debug, nil)
	if err != nil {
		return nil, fmt.Errorf("Failed instantiating event server logger: %w", err)
	}

	server := &Server{
		debug:     debug,
		verbose:   verbose,
		listeners: map[string]*Listener{},
		notify:    notify,
		logger:    eventServerLogger,
	}

	return server, nil
}

// SetLocalLocation sets the local location of this member.
// This value will be added to the Location event field if not populated from another member.
func (s *Server) SetLocalLocation(location string) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.location = location
}

// SetClusterIdentifier records the cluster UUID so that audit events emitted
// via SendSecurity can default the cluster_identifier field without each call
// site having to know it.
func (s *Server) SetClusterIdentifier(clusterIdentifier string) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.clusterIdentifier = clusterIdentifier
}

// AddListener creates and returns a new event listener. The filter argument must return true to include the event and
// false to omit the event.
//
// Warn: The filter must not call the default logger or send any events of its own. Otherwise, the event server will
// deadlock when it tries to broadcast the logging event.
func (s *Server) AddListener(projectName string, allProjects bool, filter func(logger.Logger, api.Event) bool, connection EventListenerConnection, messageTypes []string, excludeSources []EventSource, recvFunc EventHandler, excludeLocations []string) (*Listener, error) {
	if allProjects && projectName != "" {
		return nil, errors.New("Cannot specify project name when listening for events on all projects")
	}

	if filter == nil {
		filter = func(logger.Logger, api.Event) bool {
			return true
		}
	}

	listener := &Listener{
		EventListenerConnection: connection,
		messageTypes:            messageTypes,
		done:                    cancel.New(),
		id:                      uuid.New().String(),
		recvFunc:                recvFunc,

		allProjects:      allProjects,
		projectName:      projectName,
		filter:           filter,
		excludeSources:   excludeSources,
		excludeLocations: excludeLocations,
	}

	s.lock.Lock()
	defer s.lock.Unlock()

	if s.listeners[listener.id] != nil {
		return nil, fmt.Errorf("A listener with ID %q already exists", listener.id)
	}

	s.listeners[listener.id] = listener

	go listener.start()

	return listener, nil
}

// SendLifecycle broadcasts a lifecycle event and logs it to syslog.
func (s *Server) SendLifecycle(projectName string, event api.EventLifecycle) {
	// Log before Send so the server logger is called outside the broadcast lock.
	// Use s.logger (no events hook) rather than the global logger to avoid emitting
	// a spurious logging event for every lifecycle event.
	ctx := logger.Ctx{"source": event.Source, "project": projectName}
	if event.Name != "" {
		ctx["name"] = event.Name
	}

	// Flatten event.Context so each field is individually queryable
	// in the syslog output.
	maps.Copy(ctx, event.Context)

	if event.Requestor != nil {
		// Spell this "requestor" (matching api.EventLifecycle.Requestor); the legacy
		// "requester" spelling is retained only in the Loki label for back-compat.
		ctx["requestor"] = event.Requestor.Protocol + "/" + event.Requestor.Username
	}

	s.logger.Info(event.Action, ctx)

	_ = s.Send(projectName, api.EventTypeLifecycle, event)
}

// SendSecurity broadcasts a security event and logs it to syslog.
//
// The caller must ensure the event server is ready before invoking this:
// sys_startup must be emitted after NewServer returns, and sys_shutdown
// must be emitted before the server is torn down.
func (s *Server) SendSecurity(event *api.EventSecurity) {
	s.lock.Lock()
	clusterMember := s.location
	clusterIdentifier := s.clusterIdentifier
	s.lock.Unlock()

	// Flatten the event fields into the logger context so each non-zero
	// field appears as a discrete key=value on the syslog line. The
	// cluster identity values are added here for human-readable audit
	// context; they are not duplicated onto the wire.
	ctx := logger.Ctx{"name": event.Name}
	if event.RequestMethod != "" {
		ctx["request_method"] = event.RequestMethod
	}

	if event.RequestPath != "" {
		ctx["request_path"] = event.RequestPath
	}

	if event.Project != "" {
		ctx["project"] = event.Project
	}

	if event.Requestor != nil {
		if event.Requestor.Username != "" {
			ctx["requestor_username"] = event.Requestor.Username
		}

		if event.Requestor.Protocol != "" {
			ctx["requestor_protocol"] = event.Requestor.Protocol
		}

		if event.Requestor.Address != "" {
			ctx["requestor_address"] = event.Requestor.Address
		}

		if event.Requestor.UserAgent != "" {
			ctx["requestor_user_agent"] = event.Requestor.UserAgent
		}
	}

	if clusterMember != "" {
		ctx["cluster_member"] = clusterMember
	}

	if clusterIdentifier != "" {
		ctx["cluster_identifier"] = clusterIdentifier
	}

	switch event.Level {
	case "info":
		s.logger.Info(event.Description, ctx)
	default:
		// "warning" and any unrecognised level default to Warn so unknown
		// severities surface visibly rather than being silently downgraded.
		s.logger.Warn(event.Description, ctx)
	}

	_ = s.Send(event.Project, api.EventTypeSecurity, event)
}

// Send broadcasts a custom event.
func (s *Server) Send(projectName string, eventType string, eventMessage any) error {
	encodedMessage, err := json.Marshal(eventMessage)
	if err != nil {
		return err
	}

	event := api.Event{
		Type:      eventType,
		Timestamp: time.Now(),
		Metadata:  encodedMessage,
		Project:   projectName,
	}

	return s.broadcast(event, EventSourceLocal)
}

// Inject an event from another member into the local events dispatcher.
// eventSource is used to indicate where this event was received from.
func (s *Server) Inject(event api.Event, eventSource EventSource) {
	if event.Type == api.EventTypeLogging {
		// Parse the message
		logEntry := api.EventLogging{}
		err := json.Unmarshal(event.Metadata, &logEntry)
		if err != nil {
			return
		}

		if !s.debug && logEntry.Level == "debug" {
			return
		}

		if !s.debug && !s.verbose && logEntry.Level == "info" {
			return
		}
	}

	err := s.broadcast(event, eventSource)
	if err != nil {
		logger.Warn("Failed forwarding event from member", logger.Ctx{"member": event.Location, "err": err})
	}
}

func (s *Server) broadcast(event api.Event, eventSource EventSource) error {
	sourceInSlice := func(source EventSource, sources []EventSource) bool {
		return slices.Contains(sources, source)
	}

	s.lock.Lock()

	// Set the Location for local events to the local serverName if not already populated (do it here rather
	// than in Send as the lock to read s.location has been taken here already).
	if eventSource == EventSourceLocal && event.Location == "" {
		event.Location = s.location
	}

	// If a notifcation hook is present, then call it for locally produced events.
	// This can be used to send local events to another target (such as an event-hub member).
	if s.notify != nil && eventSource == EventSourceLocal {
		s.notify(event)
	}

	filterLogger := s.logger.AddContext(logger.Ctx{"source": eventSource})
	listeners := s.listeners
	for _, listener := range listeners {
		// If the event is project specific, check if the listener is requesting events from that project.
		if event.Project != "" && !listener.allProjects && event.Project != listener.projectName {
			continue
		}

		if sourceInSlice(eventSource, listener.excludeSources) {
			continue
		}

		if !slices.Contains(listener.messageTypes, event.Type) {
			continue
		}

		// If the event doesn't come from this member and has been excluded by listener, don't deliver it.
		if eventSource != EventSourceLocal && slices.Contains(listener.excludeLocations, event.Location) {
			continue
		}

		// Apply any further filters.
		if !listener.filter(filterLogger, event) {
			continue
		}

		err := listener.enqueue(event)
		if err != nil {
			// Drop a listener that does not read its events fast enough.
			delete(s.listeners, listener.id)
			listener.Close()
			continue
		}

		go func(listener *Listener, event api.Event) {
			// Check that the listener still exists
			if listener == nil {
				return
			}

			defer listener.dequeue(event)

			// Make sure we're not done already
			if listener.IsClosed() {
				// Remove the listener from the list
				s.lock.Lock()
				delete(s.listeners, listener.id)
				s.lock.Unlock()
				return
			}

			err := listener.WriteJSON(event)
			if err != nil {
				// Remove the listener from the list
				s.lock.Lock()
				delete(s.listeners, listener.id)
				s.lock.Unlock()

				listener.Close()
			}
		}(listener, event)
	}

	s.lock.Unlock()

	return nil
}

// Listener describes an event listener.
type Listener struct {
	listenerCommon

	allProjects      bool
	projectName      string
	filter           func(logger.Logger, api.Event) bool
	excludeSources   []EventSource
	excludeLocations []string
}
