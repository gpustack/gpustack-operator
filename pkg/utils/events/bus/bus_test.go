package bus

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testMessage struct {
	namespace string
	name      string
}

func (in testMessage) String() string {
	return in.namespace + "/" + in.name
}

// A publish reaches the handlers subscribed to the message's own type and no other, so a handler
// for a pointer to the message hears nothing a value publish says: the bus keys by reflect type,
// and the two are different keys. The names on the subscriptions ride in failure messages only,
// never in routing.
func TestBus_PublishReachesOnlyTheSubscribedType(t *testing.T) {
	var value testMessage
	var pointerSeen bool
	require.NoError(t, Subscribe("value", func(_ context.Context, m testMessage) error {
		value = m
		return nil
	}))
	require.NoError(t, Subscribe("pointer", func(_ context.Context, _ *testMessage) error {
		pointerSeen = true
		return nil
	}))

	require.NoError(t, Publish(context.Background(), testMessage{namespace: "ns-abc", name: "n-efg"}))

	assert.Equal(t, testMessage{namespace: "ns-abc", name: "n-efg"}, value)
	assert.False(t, pointerSeen, "a pointer handler is not a handler for the value")
}

type refusalMessage struct{}

// The three ways a subscription or a publish refuses, each on its own type so the handlers one
// case subscribes never answer another case's publish: a nil handler never subscribes, a publish
// nobody subscribed to is silent rather than an error, and a failing handler is reported by its
// own name with its error while the handlers behind it are not called.
func TestBus_SubscribeAndPublishRefusals(t *testing.T) {
	t.Run("a nil handler is refused", func(t *testing.T) {
		var nilHandler Handler[refusalMessage]
		require.Error(t, Subscribe("nil", nilHandler))
	})

	t.Run("a publish nobody subscribed to is silent", func(t *testing.T) {
		require.NoError(t, Publish(context.Background(), refusalMessage{}))
	})

	t.Run("a failing handler names itself and stops the call order", func(t *testing.T) {
		refused := errors.New("refused")
		var laterCalled bool

		require.NoError(t, Subscribe("first", func(_ context.Context, _ refusalMessage) error {
			return refused
		}))
		require.NoError(t, Subscribe("later", func(_ context.Context, _ refusalMessage) error {
			laterCalled = true
			return nil
		}))

		err := Publish(context.Background(), refusalMessage{})
		require.ErrorIs(t, err, refused)
		assert.ErrorContains(t, err, "first", "the wrapped error names the handler that failed")
		assert.False(t, laterCalled, "a failing handler stops the handlers behind it")
	})
}
