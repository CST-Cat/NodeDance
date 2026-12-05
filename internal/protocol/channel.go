package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/coder/websocket"
)

type AgentChannel interface {
	Read(context.Context) (websocket.MessageType, []byte, error)
	Write(context.Context, websocket.MessageType, []byte) error
	Close(websocket.StatusCode, string) error
	CloseNow() error
	SetReadLimit(int64)
}

func DecodeEnvelope(raw []byte) (Envelope, error) {
	var envelope Envelope
	err := DecodePayload(raw, &envelope, MaxMessageBytes)
	return envelope, err
}

func DecodePayload(raw []byte, target any, limit int) error {
	if len(raw) == 0 || len(raw) > limit {
		return errors.New("Agent payload length is invalid")
	}
	return DecodeJSON(raw, target)
}

func DecodeJSON(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if len(bytes.Trim(raw[decoder.InputOffset():], " \t\r\n")) != 0 {
		return errors.New("trailing JSON data")
	}
	return nil
}
