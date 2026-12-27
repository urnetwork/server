package connect

// A send a test knows the queue has room for: a refusal is a broken fixture.
func (self *residentIngressQueue[T]) sendForTest(item T) {
	if !self.trySend(item) {
		panic("ingress queue refused a test send")
	}
}

// A receive a test knows has an item ready.
func (self *residentIngressQueue[T]) receiveReadyForTest() T {
	item, ok := self.tryReceive()
	if !ok {
		panic("ingress queue held no item for a test receive")
	}
	return item
}
