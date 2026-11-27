// Package sdk turns a driver.Driver into a phei plugin binary and back.
//
// A plugin's main is one line:
//
//	func main() { sdk.Serve(myDriver{}) }
//
// The binary must be named phei-driver-<name> and placed in phei's plugin
// directory; phei starts, reloads and stops it.
package sdk

import (
	"context"
	"encoding/json"

	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
	pb "gitlab.autonubil.net/czeumer/phei/pkg/driverpb"
)

// HandshakeConfig keeps phei from running anything that is not a phei
// driver, and a driver from talking to an incompatible phei.
var HandshakeConfig = plugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "PHEI_PLUGIN",
	MagicCookieValue: "nenikekamen",
}

// PluginName is the key the driver is dispensed under.
const PluginName = "driver"

// Serve runs d as a plugin. It does not return.
func Serve(d driver.Driver) {
	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: HandshakeConfig,
		Plugins:         plugin.PluginSet{PluginName: &GRPCPlugin{Impl: d}},
		GRPCServer:      plugin.DefaultGRPCServer,
	})
}

// GRPCPlugin is the go-plugin glue on both sides.
type GRPCPlugin struct {
	plugin.NetRPCUnsupportedPlugin
	Impl driver.Driver
}

func (p *GRPCPlugin) GRPCServer(_ *plugin.GRPCBroker, s *grpc.Server) error {
	pb.RegisterDriverServer(s, &server{impl: p.Impl})
	return nil
}

func (p *GRPCPlugin) GRPCClient(_ context.Context, _ *plugin.GRPCBroker, c *grpc.ClientConn) (any, error) {
	return &Client{c: pb.NewDriverClient(c)}, nil
}

// server adapts a driver.Driver to the gRPC service (plugin side).
type server struct {
	pb.UnimplementedDriverServer
	impl driver.Driver
}

func (s *server) Describe(ctx context.Context, _ *pb.Empty) (*pb.Info, error) {
	info, err := s.impl.Describe(ctx)
	if err != nil {
		return nil, err
	}
	out := &pb.Info{
		Name:         info.Name,
		Version:      info.Version,
		Capabilities: capsToPB(info.Capabilities),
		Components:   info.Components,
	}
	for _, c := range info.Channels {
		out.Channels = append(out.Channels, &pb.Channel{Name: c.Name, Capabilities: capsToPB(c.Capabilities), Components: c.Components})
	}
	return out, nil
}

func (s *server) Configure(ctx context.Context, req *pb.ConfigureRequest) (*pb.Empty, error) {
	return &pb.Empty{}, s.impl.Configure(ctx, req.ConfigJson)
}

func (s *server) Deliver(ctx context.Context, d *pb.Delivery) (*pb.DeliveryRef, error) {
	ref, err := s.impl.Deliver(ctx, fromPB(d))
	if err != nil {
		return nil, err
	}
	return &pb.DeliveryRef{Ref: ref}, nil
}

func (s *server) Update(ctx context.Context, req *pb.UpdateRequest) (*pb.Empty, error) {
	return &pb.Empty{}, s.impl.Update(ctx, req.Ref, fromPB(req.Delivery))
}

func (s *server) Close(ctx context.Context, req *pb.CloseRequest) (*pb.Empty, error) {
	return &pb.Empty{}, s.impl.Close(ctx, req.Ref, driver.Close{
		Outcome: req.Outcome, AnsweredBy: req.AnsweredBy, AnsweredVia: req.AnsweredVia, Value: req.ValueJson,
	})
}

func (s *server) HandleInbound(ctx context.Context, req *pb.InboundRequest) (*pb.InboundResponse, error) {
	resp, err := s.impl.HandleInbound(ctx, driver.InboundRequest{
		Method: req.Method, Path: req.Path, Header: req.Header, Body: req.Body, Channel: req.Channel,
	})
	if err != nil {
		return nil, err
	}
	return inboundToPB(resp), nil
}

func (s *server) CompleteInbound(ctx context.Context, req *pb.InboundCompletion) (*pb.InboundResponse, error) {
	var results []driver.AnswerResult
	for _, r := range req.Results {
		results = append(results, driver.AnswerResult{
			QuestionID: r.QuestionId, Accepted: r.Accepted, Error: r.Error, Status: r.Status,
			AnsweredBy: r.AnsweredBy, AnsweredVia: r.AnsweredVia, Value: r.ValueJson,
		})
	}
	resp, err := s.impl.CompleteInbound(ctx, req.Token, results)
	if err != nil {
		return nil, err
	}
	return inboundToPB(resp), nil
}

func (s *server) Answers(_ *pb.Empty, stream grpc.ServerStreamingServer[pb.Answer]) error {
	ch, err := s.impl.Answers(stream.Context())
	if err != nil || ch == nil {
		// Block until the host hangs up: a nil channel means "never".
		<-stream.Context().Done()
		return err
	}
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case a, ok := <-ch:
			if !ok {
				return nil
			}
			if err := stream.Send(answerToPB(a)); err != nil {
				return err
			}
		}
	}
}

// Client adapts the gRPC service back to a driver.Driver (host side).
type Client struct {
	c pb.DriverClient
}

func (c *Client) Describe(ctx context.Context) (driver.Info, error) {
	info, err := c.c.Describe(ctx, &pb.Empty{})
	if err != nil {
		return driver.Info{}, err
	}
	out := driver.Info{
		Name:         info.Name,
		Version:      info.Version,
		Capabilities: capsFromPB(info.GetCapabilities()),
		Components:   info.Components,
	}
	for _, c := range info.Channels {
		out.Channels = append(out.Channels, driver.Channel{Name: c.Name, Capabilities: capsFromPB(c.GetCapabilities()), Components: c.Components})
	}
	return out, nil
}

func (c *Client) Configure(ctx context.Context, config json.RawMessage) error {
	_, err := c.c.Configure(ctx, &pb.ConfigureRequest{ConfigJson: config})
	return err
}

func (c *Client) Deliver(ctx context.Context, d driver.Delivery) (string, error) {
	ref, err := c.c.Deliver(ctx, toPB(d))
	if err != nil {
		return "", err
	}
	return ref.Ref, nil
}

func (c *Client) Update(ctx context.Context, ref string, d driver.Delivery) error {
	_, err := c.c.Update(ctx, &pb.UpdateRequest{Ref: ref, Delivery: toPB(d)})
	return err
}

func (c *Client) Close(ctx context.Context, ref string, cl driver.Close) error {
	_, err := c.c.Close(ctx, &pb.CloseRequest{
		Ref: ref, Outcome: cl.Outcome, AnsweredBy: cl.AnsweredBy, AnsweredVia: cl.AnsweredVia, ValueJson: cl.Value,
	})
	return err
}

func (c *Client) HandleInbound(ctx context.Context, req driver.InboundRequest) (driver.InboundResponse, error) {
	resp, err := c.c.HandleInbound(ctx, &pb.InboundRequest{
		Method: req.Method, Path: req.Path, Header: req.Header, Body: req.Body, Channel: req.Channel,
	})
	if err != nil {
		return driver.InboundResponse{}, err
	}
	return inboundFromPB(resp), nil
}

func (c *Client) CompleteInbound(ctx context.Context, token string, results []driver.AnswerResult) (driver.InboundResponse, error) {
	req := &pb.InboundCompletion{Token: token}
	for _, r := range results {
		req.Results = append(req.Results, &pb.AnswerResult{
			QuestionId: r.QuestionID, Accepted: r.Accepted, Error: r.Error, Status: r.Status,
			AnsweredBy: r.AnsweredBy, AnsweredVia: r.AnsweredVia, ValueJson: r.Value,
		})
	}
	resp, err := c.c.CompleteInbound(ctx, req)
	if err != nil {
		return driver.InboundResponse{}, err
	}
	return inboundFromPB(resp), nil
}

// Answers streams until ctx ends or the plugin goes away.
func (c *Client) Answers(ctx context.Context) (<-chan driver.Answer, error) {
	stream, err := c.c.Answers(ctx, &pb.Empty{})
	if err != nil {
		return nil, err
	}
	ch := make(chan driver.Answer)
	go func() {
		defer close(ch)
		for {
			// Any error ends the stream; the host notices a plugin exit on
			// its own and restarts the stream with the next generation.
			a, err := stream.Recv()
			if err != nil {
				return
			}
			select {
			case ch <- answerFromPB(a):
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func toPB(d driver.Delivery) *pb.Delivery {
	out := &pb.Delivery{
		Event: d.Event, RunId: d.RunID, QuestionId: d.QuestionID,
		Session:   &pb.Session{Id: d.Session.ID, Agent: d.Session.Agent, Principal: d.Session.Principal},
		Recipient: d.Recipient, Title: d.Title, Text: d.Text, Percent: d.Percent, Status: d.Status,
		Urgency: d.Urgency, Kind: d.Kind, DefaultJson: d.Default, SurfaceJson: d.Surface,
		AnswerUrl: d.AnswerURL, Sensitive: d.Sensitive, SchemaJson: d.Schema, Channel: d.Channel,
	}
	for _, o := range d.Options {
		out.Options = append(out.Options, &pb.Option{Id: o.ID, Label: o.Label})
	}
	return out
}

func fromPB(d *pb.Delivery) driver.Delivery {
	if d == nil {
		return driver.Delivery{}
	}
	s := d.GetSession()
	out := driver.Delivery{
		Event: d.Event, RunID: d.RunId, QuestionID: d.QuestionId,
		Session:   driver.Session{ID: s.GetId(), Agent: s.GetAgent(), Principal: s.GetPrincipal()},
		Recipient: d.Recipient, Title: d.Title, Text: d.Text, Percent: d.Percent, Status: d.Status,
		Urgency: d.Urgency, Kind: d.Kind, Default: d.DefaultJson, Surface: d.SurfaceJson,
		AnswerURL: d.AnswerUrl, Sensitive: d.Sensitive, Schema: d.SchemaJson, Channel: d.Channel,
	}
	for _, o := range d.Options {
		out.Options = append(out.Options, driver.Option{ID: o.Id, Label: o.Label})
	}
	return out
}

func answerToPB(a driver.Answer) *pb.Answer {
	return &pb.Answer{QuestionId: a.QuestionID, Identity: a.Identity, ValueJson: a.Value, Channel: a.Channel, IdentityKey: a.IdentityKey, Token: a.Token, Text: a.Text, Command: a.Command, RunId: a.RunID}
}

func answerFromPB(a *pb.Answer) driver.Answer {
	return driver.Answer{QuestionID: a.QuestionId, Identity: a.Identity, Value: a.ValueJson, Channel: a.Channel, IdentityKey: a.IdentityKey, Token: a.Token, Text: a.Text, Command: a.Command, RunID: a.RunId}
}

func inboundToPB(r driver.InboundResponse) *pb.InboundResponse {
	out := &pb.InboundResponse{Status: int32(r.Status), Header: r.Header, Body: r.Body, DeferToken: r.DeferToken}
	for _, a := range r.Answers {
		out.Answers = append(out.Answers, answerToPB(a))
	}
	return out
}

func inboundFromPB(r *pb.InboundResponse) driver.InboundResponse {
	out := driver.InboundResponse{Status: int(r.Status), Header: r.Header, Body: r.Body, DeferToken: r.DeferToken}
	for _, a := range r.Answers {
		out.Answers = append(out.Answers, answerFromPB(a))
	}
	return out
}

func capsToPB(c driver.Capabilities) *pb.Capabilities {
	return &pb.Capabilities{
		Buttons: c.Buttons, FreeText: c.FreeText, Forms: c.Forms, Threads: c.Threads,
		EditInPlace: c.EditInPlace, Inbound: c.Inbound, Secure: c.Secure,
	}
}

func capsFromPB(c *pb.Capabilities) driver.Capabilities {
	return driver.Capabilities{
		Buttons: c.GetButtons(), FreeText: c.GetFreeText(), Forms: c.GetForms(), Threads: c.GetThreads(),
		EditInPlace: c.GetEditInPlace(), Inbound: c.GetInbound(), Secure: c.GetSecure(),
	}
}
