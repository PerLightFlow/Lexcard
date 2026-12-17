package application

import (
	"github.com/dujiao-next/internal/modules/procurement/application/topup"
	procurementcontract "github.com/dujiao-next/internal/modules/procurement/contract"
)

type Options struct {
	Funding                procurementcontract.FundingGateway
	TopupPreview           procurementcontract.TopupPreviewer
	TopupWatchConnectionID uint
	Repository             procurementcontract.Repository
	Orders                 procurementcontract.OrderRepository
	ProductMappings        procurementcontract.ProductMappingReader
	SKUMappings            procurementcontract.SKUMappingReader
	Connections            procurementcontract.ConnectionProvider
	Queue                  procurementcontract.Enqueuer
	OrderLifecycle         procurementcontract.OrderLifecycle
	DownstreamCallback     procurementcontract.DownstreamCallbackEnqueuer
	BotNotifier            procurementcontract.BotFulfillmentNotifier
	Notifications          procurementcontract.FailureNotifier
}

type Service struct {
	*topup.Management
	topup              topup.Watcher
	procRepo           procurementcontract.Repository
	orderRepo          procurementcontract.OrderRepository
	mappingRepo        procurementcontract.ProductMappingReader
	skuMapRepo         procurementcontract.SKUMappingReader
	connections        procurementcontract.ConnectionProvider
	queue              procurementcontract.Enqueuer
	orderLifecycle     procurementcontract.OrderLifecycle
	downstreamCallback procurementcontract.DownstreamCallbackEnqueuer
	botNotifier        procurementcontract.BotFulfillmentNotifier
	notifications      procurementcontract.FailureNotifier
}

var _ procurementcontract.UseCase = (*Service)(nil)

func NewService(options Options) *Service {
	s := &Service{
		procRepo: options.Repository, orderRepo: options.Orders,
		mappingRepo: options.ProductMappings, skuMapRepo: options.SKUMappings,
		connections: options.Connections, queue: options.Queue,
		orderLifecycle: options.OrderLifecycle, downstreamCallback: options.DownstreamCallback,
		botNotifier: options.BotNotifier, notifications: options.Notifications,
	}
	s.topup = topup.Watcher{
		Funding: options.Funding, Alert: s.notifyProcurementFailure,
		ConnectionID: options.TopupWatchConnectionID, Preview: options.TopupPreview,
		Store: options.Repository, Orders: options.Orders, SKUs: options.SKUMappings,
		Connections: options.Connections, Queue: options.Queue, Lifecycle: options.OrderLifecycle,
		Reject: s.rejectProcurement,
	}
	s.Management = &topup.Management{Watcher: &s.topup}
	return s
}
