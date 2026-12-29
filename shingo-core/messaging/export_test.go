package messaging

// ReadLoop runs c's read loop over reader, for a test whose Core has an engine:
// that is the messaging_test package, for the engine imports this one.
func (c *Client) ReadLoop(topic string, reader kafkaReader, handler MessageHandler) {
	c.readLoop(topic, reader, handler)
}
