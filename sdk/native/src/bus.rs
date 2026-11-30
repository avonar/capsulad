//! Managed AppBus session: Connect lifecycle, inbound events, bounded call
//! workers, and routed-call replies.

use std::collections::{HashMap, VecDeque};
use std::ffi::{c_char, c_void, CString};
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Condvar, Mutex, Weak};
use std::thread::JoinHandle;
use std::time::{Duration, Instant};

use tokio::sync::{OwnedSemaphorePermit, Semaphore};

use crate::call::{CallInner, FinalStatus, InboundCall, CALLS};
use crate::client::ClientInner;
use crate::dynamic::{self, InboundKind};
use crate::ffi::{
    self, SdkError, SdkResult, BUSY, CANCELLED, CLOSED, GRPC, INTERNAL, INVALID_ARGUMENT,
    NOT_FOUND, OK, TRANSPORT,
};
use crate::registry::Registry;

pub static BUSES: Registry<BusInner> = Registry::new();

pub const WORKER_THREADS: usize = 4;
pub const JOB_QUEUE: usize = 32;
pub const LIVE_CALLS: usize = 64;
const BUS_OUT_QUEUE: usize = 256;
const DISPATCH_QUEUE: usize = 256;

// AppBus owns its connection so it can interrupt HTTP/2 writes even when
// Hyper is waiting for flow-control capacity and cannot poll the request body.
#[derive(Default)]
struct BusConnection {
    state: Mutex<(bool, Option<std::os::unix::net::UnixStream>)>,
}

impl BusConnection {
    fn stop(&self) {
        let mut state = self.state.lock().unwrap();
        state.0 = true;
        if let Some(socket) = state.1.take() {
            let _ = socket.shutdown(std::net::Shutdown::Both);
        }
    }

    async fn connect(&self, path: &str) -> std::io::Result<hyper_util::rt::TokioIo<tokio::net::UnixStream>> {
        let socket = tokio::net::UnixStream::connect(path).await?;
        let socket = socket.into_std()?;
        let mut state = self.state.lock().unwrap();
        if state.0 {
            return Err(std::io::Error::new(std::io::ErrorKind::ConnectionAborted, "AppBus closed"));
        }
        state.1 = Some(socket.try_clone()?);
        Ok(hyper_util::rt::TokioIo::new(tokio::net::UnixStream::from_std(socket)?))
    }
}

pub type ReadyFn = unsafe extern "C" fn(u64, *mut c_void);
pub type DisconnectedFn = unsafe extern "C" fn(u64, i32, *const c_char, *mut c_void);
pub type EventFn = unsafe extern "C" fn(u64, i32, *const u8, usize, *mut c_void);
pub type CallFn = unsafe extern "C" fn(u64, u64, *const u8, usize, *mut c_void);
pub type LogFn = unsafe extern "C" fn(i32, *const c_char, *mut c_void);

#[derive(Clone, Copy, Default)]
pub struct Callbacks {
    pub user_data: usize,
    pub on_ready: Option<ReadyFn>,
    pub on_disconnected: Option<DisconnectedFn>,
    pub on_event: Option<EventFn>,
    pub on_call: Option<CallFn>,
    pub on_log: Option<LogFn>,
}

enum Dispatch {
    Started,
    Inbound(Vec<u8>, OwnedSemaphorePermit),
    Disconnected(FinalStatus),
    Close,
}

#[derive(Clone)]
enum ConnState {
    Connecting,
    Ready,
    Failed(SdkError),
    Closed,
}

struct JobQueue {
    queue: Mutex<VecDeque<(u64, Vec<u8>)>>,
    cv: Condvar,
    closed: AtomicBool,
}

impl JobQueue {
    fn new() -> Arc<Self> {
        Arc::new(Self {
            queue: Mutex::new(VecDeque::new()),
            cv: Condvar::new(),
            closed: AtomicBool::new(false),
        })
    }

    fn push(&self, id: u64, info: Vec<u8>) -> bool {
        let mut queue = self.queue.lock().unwrap();
        if self.closed.load(Ordering::Acquire) || queue.len() >= JOB_QUEUE {
            return false;
        }
        queue.push_back((id, info));
        self.cv.notify_one();
        true
    }

    fn pop(&self) -> Option<(u64, Vec<u8>)> {
        let mut queue = self.queue.lock().unwrap();
        loop {
            if let Some(id) = queue.pop_front() {
                return Some(id);
            }
            if self.closed.load(Ordering::Acquire) {
                return None;
            }
            queue = self.cv.wait(queue).unwrap();
        }
    }

    fn close(&self) {
        self.closed.store(true, Ordering::Release);
        self.cv.notify_all();
    }
}

pub struct BusInner {
    pub handle: AtomicU64,
    pub client: Arc<ClientInner>,
    callbacks: Callbacks,
    out_tx: Mutex<Option<tokio::sync::mpsc::Sender<Vec<u8>>>>,
    connection: Arc<BusConnection>,
    dispatch_tx: tokio::sync::mpsc::UnboundedSender<Dispatch>,
    state: Mutex<ConnState>,
    disconnect_reason: Mutex<Option<FinalStatus>>,
    state_cv: Condvar,
    disconnect_fired: AtomicBool,
    closing: AtomicBool,
    task: Mutex<Option<tokio::task::JoinHandle<()>>>,
    dispatch_join: Mutex<Option<JoinHandle<()>>>,
    workers: Mutex<Vec<JoinHandle<()>>>,
    jobs: Arc<JobQueue>,
    calls: Mutex<HashMap<String, Weak<InboundCall>>>,
    live_calls: AtomicUsize,
}

/* ------------------------------------------------------------------ *
 * Session open
 * ------------------------------------------------------------------ */

pub fn open(client: Arc<ClientInner>, callbacks: Callbacks) -> SdkResult<u64> {
    client.ensure_open()?;

    let (out_tx, out_rx) = tokio::sync::mpsc::channel::<Vec<u8>>(BUS_OUT_QUEUE);
    let (dispatch_tx, dispatch_rx) = tokio::sync::mpsc::unbounded_channel::<Dispatch>();
    let connection = Arc::new(BusConnection::default());
    let dispatch_permits = Arc::new(Semaphore::new(DISPATCH_QUEUE));

    let bus = Arc::new(BusInner {
        handle: AtomicU64::new(0),
        client: client.clone(),
        callbacks,
        out_tx: Mutex::new(Some(out_tx.clone())),
        connection: connection.clone(),
        dispatch_tx: dispatch_tx.clone(),
        state: Mutex::new(ConnState::Connecting),
        disconnect_reason: Mutex::new(None),
        state_cv: Condvar::new(),
        disconnect_fired: AtomicBool::new(false),
        closing: AtomicBool::new(false),
        task: Mutex::new(None),
        dispatch_join: Mutex::new(None),
        workers: Mutex::new(Vec::new()),
        jobs: JobQueue::new(),
        calls: Mutex::new(HashMap::new()),
        live_calls: AtomicUsize::new(0),
    });

    let id = BUSES.insert(bus.clone());
    bus.handle.store(id, Ordering::Release);
    client.add_bus_child(id);

    // Hello and READY are queued before the transport task exists, so the
    // stream can never wait for a first message from the caller.
    out_tx
        .try_send(dynamic::app_hello(&client.run_id)?)
        .map_err(|_| SdkError::new(INTERNAL, "cannot queue AppHello"))?;
    out_tx
        .try_send(dynamic::app_ready()?)
        .map_err(|_| SdkError::new(INTERNAL, "cannot queue AppReady"))?;

    let dispatch_bus = bus.clone();
    let dispatch_join = std::thread::Builder::new()
        .name("capsulad-bus-dispatch".into())
        .spawn(move || dispatch_loop(dispatch_bus, dispatch_rx))
        .map_err(|e| SdkError::new(INTERNAL, format!("cannot start bus dispatch: {e}")))?;
    *bus.dispatch_join.lock().unwrap() = Some(dispatch_join);

    let socket = client.socket.clone();
    let run_id = client.run_id.clone();
    let task = crate::runtime::runtime().spawn(bus_transport(
        socket,
        run_id,
        out_rx,
        connection,
        dispatch_tx,
        dispatch_permits,
        bus.clone(),
    ));
    *bus.task.lock().unwrap() = Some(task);

    for index in 0..WORKER_THREADS {
        let weak = Arc::downgrade(&bus);
        let jobs = bus.jobs.clone();
        let join = std::thread::Builder::new()
            .name(format!("capsulad-bus-worker-{index}"))
            .spawn(move || worker_loop(weak, jobs))
            .map_err(|e| SdkError::new(INTERNAL, format!("cannot start bus worker: {e}")))?;
        bus.workers.lock().unwrap().push(join);
    }

    Ok(id)
}

/* ------------------------------------------------------------------ *
 * Transport task
 * ------------------------------------------------------------------ */

async fn bus_transport(
    socket: String,
    run_id: String,
    mut out_rx: tokio::sync::mpsc::Receiver<Vec<u8>>,
    connection: Arc<BusConnection>,
    dispatch: tokio::sync::mpsc::UnboundedSender<Dispatch>,
    permits: Arc<Semaphore>,
    bus: Arc<BusInner>,
) {
    let request_stream = async_stream::stream! {
        while let Some(bytes) = out_rx.recv().await {
            yield crate::call::RawMessage(bytes);
        }
    };
    let mut request = tonic::Request::new(request_stream);
    if let Ok(value) = tonic::metadata::MetadataValue::try_from(run_id.as_str()) {
        request.metadata_mut().insert("capsulad-run-id", value);
    }
    let path: http::uri::PathAndQuery = match "/capsulad.framework.v1.AppBusService/Connect".parse()
    {
        Ok(path) => path,
        Err(err) => {
            bus.transport_disconnected(&dispatch, FinalStatus::error(
                INTERNAL, 13, err.to_string(),
            ));
            return;
        }
    };
    let connector = tower::service_fn(move |_| {
        let connection = connection.clone();
        let socket = socket.clone();
        async move { connection.connect(&socket).await }
    });
    let channel = match tonic::transport::Endpoint::from_static("http://[::]:50051")
        .connect_timeout(crate::runtime::DEFAULT_CONNECT_TIMEOUT)
        .connect_with_connector(connector).await
    {
        Ok(channel) => channel,
        Err(err) => {
            bus.transport_disconnected(&dispatch, FinalStatus::error(
                TRANSPORT, -1, err.to_string(),
            ));
            return;
        }
    };

    let mut grpc = tonic::client::Grpc::new(channel);
    if let Err(status) = grpc.ready().await {
        bus.transport_disconnected(&dispatch, FinalStatus::error(
            TRANSPORT, -1, status.to_string(),
        ));
        return;
    }

    let response = match grpc.streaming(request, path, crate::call::RawCodec).await {
        Ok(response) => response,
        Err(status) => {
            bus.transport_disconnected(&dispatch, FinalStatus::error(
                GRPC, status.code() as i32, status.message().to_string(),
            ));
            return;
        }
    };

    if dispatch.send(Dispatch::Started).is_err() {
        return;
    }
    let mut stream = response.into_inner();
    loop {
        match stream.message().await {
            Ok(Some(raw)) => {
                let Ok(permit) = Arc::clone(&permits).acquire_owned().await else {
                    return;
                };
                if dispatch.send(Dispatch::Inbound(raw.0, permit)).is_err() {
                    return;
                }
            }
            Ok(None) => {
                bus.transport_disconnected(&dispatch, FinalStatus::error(
                    OK, 0, "bus stream closed by daemon",
                ));
                return;
            }
            Err(status) => {
                bus.transport_disconnected(&dispatch, FinalStatus::error(
                    GRPC, status.code() as i32, status.message().to_string(),
                ));
                return;
            }
        }
    }
}


/* ------------------------------------------------------------------ *
 * Dispatch
 * ------------------------------------------------------------------ */

fn dispatch_loop(bus: Arc<BusInner>, mut rx: tokio::sync::mpsc::UnboundedReceiver<Dispatch>) {
    crate::threads::enter();
    while let Some(event) = rx.blocking_recv() {
        match event {
            Dispatch::Started => bus.handle_started(),
            Dispatch::Inbound(bytes, permit) => {
                bus.handle_inbound(&bytes);
                drop(permit);
                if bus.closing.load(Ordering::Acquire) || bus.disconnect_fired.load(Ordering::Acquire) {
                    break;
                }
            }
            Dispatch::Disconnected(status) => {
                bus.finish_disconnect(status);
                break;
            }
            Dispatch::Close => {
                bus.finish_disconnect(FinalStatus::error(OK, 0, "bus closed by client"));
                break;
            }
        }
    }
    bus.connection.stop();
    bus.cancel_pending("app bus session closed");
    if !bus.disconnect_fired.load(Ordering::Acquire) {
        bus.finish_disconnect(FinalStatus::error(OK, 0, "bus session closed"));
    }
    let mut state = bus.state.lock().unwrap();
    if !matches!(*state, ConnState::Failed(_)) {
        *state = ConnState::Closed;
    }
    bus.state_cv.notify_all();
    drop(state);
    crate::threads::leave();
}

impl BusInner {
    fn transport_disconnected(
        &self,
        dispatch: &tokio::sync::mpsc::UnboundedSender<Dispatch>,
        status: FinalStatus,
    ) {
        let status = {
            let mut reason = self.disconnect_reason.lock().unwrap();
            reason.get_or_insert(status).clone()
        };
        let _ = dispatch.send(Dispatch::Disconnected(status));
    }

    fn set_state(&self, state: ConnState) {
        *self.state.lock().unwrap() = state;
        self.state_cv.notify_all();
    }

    fn handle_started(&self) {
        if self.closing.load(Ordering::Acquire) {
            return;
        }
        self.fire_ready();
        // Readiness becomes visible only after on_ready has returned.
        self.set_state(ConnState::Ready);
    }

    fn handle_inbound(self: &Arc<Self>, bytes: &[u8]) {
        if self.closing.load(Ordering::Acquire) {
            return;
        }
        match dynamic::decode_inbound(bytes) {
            Ok(InboundKind::Call {
                call_id,
                caller_run_id,
                service,
                rpc,
                deadline_monotonic_ns,
            }) => self.begin_call(call_id, caller_run_id, service, rpc, deadline_monotonic_ns),
            Ok(InboundKind::CallData { call_id, payload }) => {
                if let Some(call) = self.lookup_call(&call_id) {
                    if let Err(err) = call.push_data(payload) {
                        let _ = call.abort(8, &err.message);
                    }
                } else {
                    self.log(1, &format!("call data for unknown call {call_id}"));
                }
            }
            Ok(InboundKind::CallHalfClose { call_id }) => {
                if let Some(call) = self.lookup_call(&call_id) {
                    if let Err(err) = call.push_end(FinalStatus::ok()) {
                        let _ = call.abort(8, &err.message);
                    }
                }
            }
            Ok(InboundKind::CallCancel { call_id }) => {
                if let Some(call) = self.lookup_call(&call_id) {
                    let _ = call.push_end(FinalStatus::error(
                        CANCELLED,
                        1,
                        "caller cancelled the call",
                    ));
                }
            }
            Ok(InboundKind::Event { kind, json }) => self.emit_event(kind, &json),
            Ok(InboundKind::Unknown(detail)) => self.log(1, &detail),
            Err(err) => self.log(2, &err.message),
        }
    }

    fn lookup_call(&self, call_id: &str) -> Option<Arc<InboundCall>> {
        self.calls
            .lock()
            .unwrap()
            .get(call_id)
            .and_then(|weak| weak.upgrade())
    }

    fn begin_call(
        self: &Arc<Self>,
        call_id: String,
        caller_run_id: String,
        service: String,
        rpc: String,
        deadline_monotonic_ns: u64,
    ) {
        if self.live_calls.load(Ordering::Acquire) >= LIVE_CALLS {
            self.reject_call(&call_id, 8, "too many live inbound calls on this bus");
            return;
        }

        let (request_desc, response_desc) =
            self.client
                .with_pool(|pool| match dynamic::resolve_method(pool, &service, &rpc) {
                    Ok(method) => (Some(method.input()), Some(method.output())),
                    Err(_) => (None, None),
                });

        let Some(out) = self.out_tx.lock().unwrap().clone() else {
            return;
        };

        // Reserve a terminal slot before exposing the call to a handler. A
        // completed call keeps its slot occupied until the transport drains it,
        // so churn cannot create an unbounded backlog of pending terminals.
        let terminal_out = match out.clone().try_reserve_owned() {
            Ok(permit) => permit,
            Err(tokio::sync::mpsc::error::TrySendError::Full(_)) => {
                self.reject_call(&call_id, 8, "AppBus outbound queue is full");
                return;
            }
            Err(tokio::sync::mpsc::error::TrySendError::Closed(_)) => return,
        };

        let weak = Arc::downgrade(self);
        let cleanup_call_id = call_id.clone();
        let cleanup: Box<dyn FnOnce() + Send> = Box::new(move || {
            if let Some(bus) = weak.upgrade() {
                bus.remove_call(&cleanup_call_id);
            }
        });

        let call = InboundCall::new(
            self.client.clone(),
            call_id.clone(),
            service,
            rpc,
            request_desc,
            response_desc,
            out,
            terminal_out,
            cleanup,
        );
        let id = CALLS.insert(Arc::new(CallInner::In(call.clone())));
        call.handle.store(id, Ordering::Release);
        self.client.add_call_child(id);
        self.calls
            .lock()
            .unwrap()
            .insert(call_id, Arc::downgrade(&call));
        self.live_calls.fetch_add(1, Ordering::AcqRel);

        let info = serde_json::json!({
            "call_id": call.call_id,
            "caller_run_id": caller_run_id,
            "grpc_service": call.service,
            "rpc_name": call.method,
            "deadline_monotonic_ns": deadline_monotonic_ns,
        });
        let info = serde_json::to_vec(&info).unwrap_or_default();
        if !self.jobs.push(id, info) {
            let _ = call.end(8, "inbound call queue is full");
            call.release_ref();
        }
    }

    fn reject_call(&self, call_id: &str, code: i32, detail: &str) {
        let Ok(frame) = dynamic::app_call_reply_end(call_id, code, detail) else {
            return;
        };
        self.reject_frame(frame, || {});
    }

    fn reject_frame(&self, frame: Vec<u8>, on_full: impl FnOnce()) {
        let status = {
            let out = self.out_tx.lock().unwrap();
            let mut reason = self.disconnect_reason.lock().unwrap();
            let result = out.as_ref().map(|out| out.try_send(frame));
            if matches!(result, Some(Err(tokio::sync::mpsc::error::TrySendError::Full(_)))) {
                on_full();
                // The send and reason commitment share close's lock, so close
                // cannot report success after this send observed saturation.
                if reason.is_none() && !self.closing.load(Ordering::Acquire) {
                    let status = FinalStatus::error(TRANSPORT, 8, "AppBus outbound queue is full");
                    *reason = Some(status.clone());
                    Some(status)
                } else {
                    None
                }
            } else {
                None
            }
        };
        if let Some(status) = status {
            self.connection.stop();
            self.out_tx.lock().unwrap().take();
            if let Some(task) = self.task.lock().unwrap().take() {
                task.abort();
            }
            self.finish_disconnect(status);
        }
    }

    fn remove_call(&self, call_id: &str) {
        self.calls.lock().unwrap().remove(call_id);
        let previous = self.live_calls.load(Ordering::Acquire);
        if previous > 0 {
            self.live_calls.fetch_sub(1, Ordering::AcqRel);
        }
    }

    fn fire_ready(&self) {
        if let Some(callback) = self.callbacks.on_ready {
            let handle = self.handle.load(Ordering::Acquire);
            let user = self.callbacks.user_data as *mut c_void;
            let _ = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| unsafe {
                callback(handle, user);
            }));
        }
    }

    fn fire_disconnect(&self, status: &FinalStatus) {
        if self.disconnect_fired.swap(true, Ordering::AcqRel) {
            return;
        }
        if let Some(callback) = self.callbacks.on_disconnected {
            let handle = self.handle.load(Ordering::Acquire);
            let user = self.callbacks.user_data as *mut c_void;
            let detail = CString::new(status.detail.replace('\0', "")).unwrap_or_default();
            let _ = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| unsafe {
                callback(handle, status.status, detail.as_ptr(), user);
            }));
        }
    }

    fn cancel_pending(&self, detail: &str) {
        let pending: Vec<Arc<InboundCall>> = self
            .calls
            .lock()
            .unwrap()
            .values()
            .filter_map(|weak| weak.upgrade())
            .collect();
        for call in pending {
            let _ = call.push_end(FinalStatus::error(CANCELLED, 1, detail));
        }
    }

    fn finish_disconnect(&self, status: FinalStatus) {
        let status = {
            let mut reason = self.disconnect_reason.lock().unwrap();
            reason.get_or_insert(status).clone()
        };
        self.cancel_pending("app bus disconnected");
        if status.status == OK {
            self.set_state(ConnState::Closed);
        } else {
            self.set_state(ConnState::Failed(SdkError {
                status: status.status,
                message: status.detail.clone(),
                grpc_code: Some(status.code),
            }));
        }
        self.fire_disconnect(&status);
    }

    fn emit_event(&self, kind: i32, json: &[u8]) {
        let Some(callback) = self.callbacks.on_event else {
            return;
        };
        let handle = self.handle.load(Ordering::Acquire);
        let user = self.callbacks.user_data as *mut c_void;
        let _ = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| unsafe {
            callback(handle, kind, json.as_ptr(), json.len(), user);
        }));
    }

    fn emit_call(&self, call: u64, info: &[u8]) {
        let Some(callback) = self.callbacks.on_call else {
            return;
        };
        let handle = self.handle.load(Ordering::Acquire);
        let user = self.callbacks.user_data as *mut c_void;
        let _ = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| unsafe {
            callback(handle, call, info.as_ptr(), info.len(), user);
        }));
    }

    fn log(&self, level: i32, message: &str) {
        if let Some(callback) = self.callbacks.on_log {
            let user = self.callbacks.user_data as *mut c_void;
            let message = CString::new(message.replace('\0', "")).unwrap_or_default();
            let _ = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| unsafe {
                callback(level, message.as_ptr(), user);
            }));
        }
    }

    pub fn notify_invocation(
        &self,
        invocation_id: &str,
        accepted: bool,
        detail: &str,
    ) -> SdkResult<()> {
        self.send_control(dynamic::app_invocation_result(
            invocation_id,
            accepted,
            detail,
        )?)
    }

    pub fn notify_action(
        &self,
        invocation_id: &str,
        succeeded: bool,
        detail: &str,
    ) -> SdkResult<()> {
        self.send_control(dynamic::app_action_result(
            invocation_id,
            succeeded,
            detail,
        )?)
    }

    fn send_control(&self, frame: Vec<u8>) -> SdkResult<()> {
        let guard = self.out_tx.lock().unwrap();
        let out = guard
            .as_ref()
            .ok_or_else(|| SdkError::new(CLOSED, "AppBus session is closed"))?;
        out.try_send(frame).map_err(|err| match err {
            tokio::sync::mpsc::error::TrySendError::Full(_) => {
                SdkError::new(BUSY, "AppBus outbound queue is full")
            }
            tokio::sync::mpsc::error::TrySendError::Closed(_) => {
                SdkError::new(CLOSED, "AppBus session is closed")
            }
        })
    }

    pub fn wait_ready(&self, timeout_ms: u32) -> SdkResult<()> {
        let deadline = if timeout_ms == 0 || timeout_ms == u32::MAX {
            None
        } else {
            Some(Instant::now() + Duration::from_millis(u64::from(timeout_ms)))
        };
        let mut state = self.state.lock().unwrap();
        loop {
            match &*state {
                ConnState::Ready => return Ok(()),
                ConnState::Failed(err) => return Err(err.clone()),
                ConnState::Closed => return Err(SdkError::new(CLOSED, "bus session is closed")),
                ConnState::Connecting => {}
            }
            state = match deadline {
                None => self.state_cv.wait(state).unwrap(),
                Some(deadline) => {
                    let now = Instant::now();
                    if now >= deadline {
                        return Err(SdkError::new(
                            ffi::TIMEOUT,
                            "bus did not become ready before the timeout",
                        ));
                    }
                    self.state_cv.wait_timeout(state, deadline - now).unwrap().0
                }
            };
        }
    }

    pub fn info_json(&self) -> Vec<u8> {
        let state = match &*self.state.lock().unwrap() {
            ConnState::Connecting => "connecting",
            ConnState::Ready => "ready",
            ConnState::Failed(_) => "failed",
            ConnState::Closed => "closed",
        };
        let value = serde_json::json!({
            "kind": "bus",
            "run_id": self.client.run_id,
            "app_id": self.client.app_id,
            "state": state,
            "live_calls": self.live_calls.load(Ordering::Acquire),
        });
        serde_json::to_vec(&value).unwrap_or_else(|_| b"{}".to_vec())
    }

    pub fn close(self: &Arc<Self>) -> SdkResult<()> {
        {
            let mut reason = self.disconnect_reason.lock().unwrap();
            if self.closing.swap(true, Ordering::AcqRel) {
                return Ok(());
            }
            reason.get_or_insert_with(|| FinalStatus::error(OK, 0, "bus closed by client"));
        }

        // Wake every handler before joining its worker.
        self.cancel_pending("bus closed by client");

        self.connection.stop();
        if let Some(task) = self.task.lock().unwrap().take() {
            task.abort();
        }
        self.out_tx.lock().unwrap().take();
        self.jobs.close();

        // Deliver the intentional-close callback before returning.
        let _ = self.dispatch_tx.send(Dispatch::Close);
        if let Some(join) = self.dispatch_join.lock().unwrap().take() {
            let _ = join.join();
        }
        for join in self.workers.lock().unwrap().drain(..) {
            let _ = join.join();
        }

        let id = self.handle.load(Ordering::Acquire);
        BUSES.remove(id);
        self.client.remove_bus_child(id);
        Ok(())
    }
}

/* ------------------------------------------------------------------ *
 * Bounded workers
 * ------------------------------------------------------------------ */

fn worker_loop(bus: Weak<BusInner>, jobs: Arc<JobQueue>) {
    crate::threads::enter();
    while let Some((handle, info)) = jobs.pop() {
        let Some(bus) = bus.upgrade() else {
            break;
        };
        let Some(call) = CALLS.get(handle).and_then(|inner| inner.inbound()) else {
            continue;
        };
        let has_handler = bus.callbacks.on_call.is_some();
        bus.emit_call(handle, &info);

        // A callback that retained the call may finish asynchronously.
        if call.refs() == 1 && !call.is_ended() {
            if has_handler {
                let _ = call.end(13, "handler returned without ending the call");
            } else {
                let _ = call.end(0, "");
            }
        }
        call.release_ref();
    }
    crate::threads::leave();
}

/* ------------------------------------------------------------------ *
 * Public operations
 * ------------------------------------------------------------------ */

pub fn open_for_handle(client: u64, callbacks: Callbacks) -> SdkResult<u64> {
    if crate::threads::is_callback_thread() {
        return Err(SdkError::new(
            BUSY,
            "bus_open cannot be called from an SDK callback thread",
        ));
    }
    let client = crate::client::CLIENTS
        .get(client)
        .ok_or_else(|| SdkError::new(NOT_FOUND, "unknown client handle"))?;
    if client.is_remote() {
        return Err(SdkError::new(
            INVALID_ARGUMENT,
            "the app bus is only available on a supervised client, not a remote gRPC channel",
        ));
    }
    open(client, callbacks)
}

pub fn close_handle(handle: u64) -> SdkResult<()> {
    if handle == 0 {
        return Err(SdkError::new(INVALID_ARGUMENT, "invalid bus handle"));
    }
    if crate::threads::is_callback_thread() {
        return Err(SdkError::new(
            BUSY,
            "bus_close cannot be called from an SDK callback thread",
        ));
    }
    let bus = BUSES
        .get(handle)
        .ok_or_else(|| SdkError::new(NOT_FOUND, "unknown bus handle"))?;
    bus.close()
}

pub fn ready_handle(handle: u64, timeout_ms: u32) -> SdkResult<()> {
    if crate::threads::is_callback_thread() {
        return Err(SdkError::new(
            BUSY,
            "bus_ready cannot be called from an SDK callback thread",
        ));
    }
    let bus = BUSES
        .get(handle)
        .ok_or_else(|| SdkError::new(NOT_FOUND, "unknown bus handle"))?;
    bus.wait_ready(timeout_ms)
}

pub fn notify_invocation(
    handle: u64,
    invocation_id: &str,
    accepted: bool,
    detail: &str,
) -> SdkResult<()> {
    let bus = BUSES
        .get(handle)
        .ok_or_else(|| SdkError::new(NOT_FOUND, "unknown bus handle"))?;
    bus.notify_invocation(invocation_id, accepted, detail)
}

pub fn notify_action(
    handle: u64,
    invocation_id: &str,
    succeeded: bool,
    detail: &str,
) -> SdkResult<()> {
    let bus = BUSES
        .get(handle)
        .ok_or_else(|| SdkError::new(NOT_FOUND, "unknown bus handle"))?;
    bus.notify_action(invocation_id, succeeded, detail)
}

pub fn bus_info(handle: u64) -> Option<Vec<u8>> {
    BUSES.get(handle).map(|bus| bus.info_json())
}

pub fn cancel_all_for_client(client: &Arc<ClientInner>) -> (Vec<u64>, Vec<u64>) {
    client.take_children()
}

#[cfg(test)]
mod tests {
    fn test_bus() -> (Arc<BusInner>, tokio::sync::mpsc::Receiver<Vec<u8>>, tokio::sync::mpsc::UnboundedReceiver<Dispatch>) {
        let origin = "http://127.0.0.1:1";
        let channel = tonic::transport::Endpoint::from_static(origin).connect_lazy();
        let client = ClientInner::new_remote(origin.into(), channel);
        let (out, out_rx) = tokio::sync::mpsc::channel(1);
        let (dispatch_tx, dispatch_rx) = tokio::sync::mpsc::unbounded_channel();
        let bus = Arc::new(BusInner {
            handle: AtomicU64::new(0),
            client,
            callbacks: Callbacks::default(),
            out_tx: Mutex::new(Some(out)),
            connection: Arc::new(BusConnection::default()),
            dispatch_tx,
            state: Mutex::new(ConnState::Ready),
            disconnect_reason: Mutex::new(None),
            state_cv: Condvar::new(),
            disconnect_fired: AtomicBool::new(false),
            closing: AtomicBool::new(false),
            task: Mutex::new(None),
            dispatch_join: Mutex::new(None),
            workers: Mutex::new(Vec::new()),
            jobs: JobQueue::new(),
            calls: Mutex::new(HashMap::new()),
            live_calls: AtomicUsize::new(0),
        });
        (bus, out_rx, dispatch_rx)
    }

    #[test]
    fn transport_failure_detected_before_close_survives_delayed_dispatch() {
        let _guard = crate::runtime::runtime().enter();
        let (bus, _out_rx, dispatch_rx) = test_bus();
        // Close while dispatch is delayed behind an inbound event. The loop
        // exits on that event without consuming the queued disconnect.
        let permit = Arc::new(Semaphore::new(1)).try_acquire_owned().unwrap();
        assert!(bus.dispatch_tx.send(Dispatch::Inbound(Vec::new(), permit)).is_ok());
        bus.transport_disconnected(&bus.dispatch_tx, FinalStatus::error(TRANSPORT, -1, "connection lost"));
        bus.close().unwrap();
        drop(_guard);
        dispatch_loop(bus.clone(), dispatch_rx);
        assert!(matches!(&*bus.state.lock().unwrap(), ConnState::Failed(err) if err.status == TRANSPORT && err.message == "connection lost"));
        assert!(bus.disconnect_fired.load(Ordering::Acquire));
    }

    #[test]
    fn closed_outbound_queue_waits_for_transport_reason() {
        let _guard = crate::runtime::runtime().enter();
        let (bus, out_rx, dispatch_rx) = test_bus();
        drop(out_rx);
        bus.begin_call("call".into(), "caller".into(), "service".into(), "method".into(), 0);
        bus.reject_call("rejected", 8, "full");
        assert!(bus.disconnect_reason.lock().unwrap().is_none());
        assert!(!bus.disconnect_fired.load(Ordering::Acquire));
        assert!(!bus.connection.state.lock().unwrap().0);
        bus.transport_disconnected(&bus.dispatch_tx, FinalStatus::error(GRPC, 13, "stream reset"));
        drop(_guard);
        dispatch_loop(bus.clone(), dispatch_rx);
        assert!(matches!(&*bus.state.lock().unwrap(), ConnState::Failed(err) if err.status == GRPC && err.grpc_code == Some(13) && err.message == "stream reset"));
    }

    #[test]
    fn saturated_rejection_records_overload_before_stopping_connection() {
        let runtime = crate::runtime::runtime();
        let _guard = runtime.enter();
        let origin = "http://127.0.0.1:1";
        let channel = tonic::transport::Endpoint::from_static(origin).connect_lazy();
        let client = ClientInner::new_remote(origin.into(), channel);
        let (out, _out_rx) = tokio::sync::mpsc::channel(1);
        out.try_send(vec![42]).unwrap();
        let (dispatch_tx, _dispatch_rx) = tokio::sync::mpsc::unbounded_channel();
        let connection = Arc::new(BusConnection::default());
        let bus = BusInner {
            handle: AtomicU64::new(0),
            client,
            callbacks: Callbacks::default(),
            out_tx: Mutex::new(Some(out)),
            connection: connection.clone(),
            dispatch_tx,
            state: Mutex::new(ConnState::Ready),
            disconnect_reason: Mutex::new(None),
            state_cv: Condvar::new(),
            disconnect_fired: AtomicBool::new(false),
            closing: AtomicBool::new(false),
            task: Mutex::new(None),
            dispatch_join: Mutex::new(None),
            workers: Mutex::new(Vec::new()),
            jobs: JobQueue::new(),
            calls: Mutex::new(HashMap::new()),
            live_calls: AtomicUsize::new(0),
        };
        bus.reject_call("rejected", 8, "full");
        assert!(matches!(&*bus.state.lock().unwrap(), ConnState::Failed(err) if err.status == TRANSPORT && err.grpc_code == Some(8)));
        assert!(bus.disconnect_fired.load(Ordering::Acquire));
        assert!(connection.state.lock().unwrap().0);
        bus.finish_disconnect(FinalStatus::error(OK, 0, "bus closed by client"));
        assert!(matches!(&*bus.state.lock().unwrap(), ConnState::Failed(err) if err.status == TRANSPORT && err.grpc_code == Some(8)));
    }

    #[test]
    fn saturated_rejection_commits_before_concurrent_close() {
        unsafe extern "C" fn disconnected(_: u64, status: i32, _: *const c_char, user: *mut c_void) {
            let tx = unsafe { &*(user as *const std::sync::mpsc::Sender<i32>) };
            tx.send(status).unwrap();
        }

        let _guard = crate::runtime::runtime().enter();
        let (mut bus, _out_rx, dispatch_rx) = test_bus();
        let (callback_tx, callback_rx) = std::sync::mpsc::channel::<i32>();
        let callback_user = Arc::into_raw(Arc::new(callback_tx));
        Arc::get_mut(&mut bus).unwrap().callbacks = Callbacks {
            on_disconnected: Some(disconnected),
            user_data: callback_user as usize,
            ..Callbacks::default()
        };
        bus.out_tx.lock().unwrap().as_ref().unwrap().try_send(vec![42]).unwrap();
        let dispatcher = bus.clone();
        *bus.dispatch_join.lock().unwrap() = Some(std::thread::spawn(move || dispatch_loop(dispatcher, dispatch_rx)));

        let (full_tx, full_rx) = std::sync::mpsc::channel();
        let (resume_tx, resume_rx) = std::sync::mpsc::channel();
        let rejector = bus.clone();
        let reject = std::thread::spawn(move || {
            let frame = dynamic::app_call_reply_end("rejected", 8, "full").unwrap();
            rejector.reject_frame(frame, || {
                full_tx.send(()).unwrap();
                resume_rx.recv_timeout(Duration::from_secs(2)).unwrap();
            });
        });
        full_rx.recv_timeout(Duration::from_secs(2)).unwrap();
        assert!(matches!(bus.disconnect_reason.try_lock(), Err(std::sync::TryLockError::WouldBlock)));
        let (started_tx, started_rx) = std::sync::mpsc::channel();
        let closer = bus.clone();
        let close = std::thread::spawn(move || {
            started_tx.send(()).unwrap();
            closer.close().unwrap();
        });
        started_rx.recv_timeout(Duration::from_secs(2)).unwrap();
        resume_tx.send(()).unwrap();
        reject.join().unwrap();
        close.join().unwrap();
        drop(unsafe { Arc::from_raw(callback_user) });
        assert_eq!(callback_rx.recv_timeout(Duration::from_secs(2)).unwrap(), TRANSPORT);
        assert!(callback_rx.try_recv().is_err());
        assert!(matches!(&*bus.state.lock().unwrap(), ConnState::Failed(err) if err.status == TRANSPORT && err.grpc_code == Some(8)));
    }

    #[test]
    fn intentional_close_wins_over_later_transport_failure() {
        let _guard = crate::runtime::runtime().enter();
        let origin = "http://127.0.0.1:1";
        let channel = tonic::transport::Endpoint::from_static(origin).connect_lazy();
        let client = ClientInner::new_remote(origin.into(), channel);
        let (out, _out_rx) = tokio::sync::mpsc::channel(1);
        let (dispatch_tx, _dispatch_rx) = tokio::sync::mpsc::unbounded_channel();
        let bus = Arc::new(BusInner {
            handle: AtomicU64::new(0),
            client,
            callbacks: Callbacks::default(),
            out_tx: Mutex::new(Some(out)),
            connection: Arc::new(BusConnection::default()),
            dispatch_tx,
            state: Mutex::new(ConnState::Ready),
            disconnect_reason: Mutex::new(None),
            state_cv: Condvar::new(),
            disconnect_fired: AtomicBool::new(false),
            closing: AtomicBool::new(false),
            task: Mutex::new(None),
            dispatch_join: Mutex::new(None),
            workers: Mutex::new(Vec::new()),
            jobs: JobQueue::new(),
            calls: Mutex::new(HashMap::new()),
            live_calls: AtomicUsize::new(0),
        });
        bus.close().unwrap();
        bus.finish_disconnect(FinalStatus::error(TRANSPORT, -1, "socket interrupted"));
        assert!(matches!(&*bus.state.lock().unwrap(), ConnState::Closed));
        assert_eq!(bus.disconnect_reason.lock().unwrap().as_ref().unwrap().detail, "bus closed by client");
    }

    #[test]
    fn stopping_connection_interrupts_backpressured_socket() {
        use std::io::Write;
        let (mut writer, _peer) = std::os::unix::net::UnixStream::pair().unwrap();
        writer.set_nonblocking(true).unwrap();
        let connection = BusConnection::default();
        connection.state.lock().unwrap().1 = Some(writer.try_clone().unwrap());
        let data = [0u8; 16384];
        let mut backpressured = false;
        for _ in 0..4096 {
            match writer.write(&data) {
                Ok(0) => panic!("socket closed before backpressure"),
                Ok(_) => {}
                Err(err) if err.kind() == std::io::ErrorKind::WouldBlock => {
                    backpressured = true;
                    break;
                }
                Err(err) => panic!("unexpected write error: {err}"),
            }
        }
        assert!(backpressured, "socket did not reach backpressure");
        connection.stop();
        assert_eq!(writer.write(&data).unwrap_err().kind(), std::io::ErrorKind::BrokenPipe);
    }

    #[test]
    fn full_request_queue_half_close_ends_with_resource_exhausted() {
        let _guard = crate::runtime::runtime().enter();
        let origin = "http://127.0.0.1:1";
        let channel = tonic::transport::Endpoint::from_static(origin).connect_lazy();
        let client = ClientInner::new_remote(origin.into(), channel);
        let (out, mut out_rx) = tokio::sync::mpsc::channel(2);
        let terminal_out = out.clone().try_reserve_owned().unwrap();
        let (dispatch_tx, _dispatch_rx) = tokio::sync::mpsc::unbounded_channel();
        let call = InboundCall::new(
            client.clone(), "call".into(), "service".into(), "method".into(),
            None, None, out.clone(), terminal_out, Box::new(|| {}),
        );
        let bus = Arc::new(BusInner {
            handle: AtomicU64::new(0),
            client,
            callbacks: Callbacks::default(),
            out_tx: Mutex::new(Some(out.clone())),
            connection: Arc::new(BusConnection::default()),
            dispatch_tx,
            state: Mutex::new(ConnState::Ready),
            disconnect_reason: Mutex::new(None),
            state_cv: Condvar::new(),
            disconnect_fired: AtomicBool::new(false),
            closing: AtomicBool::new(false),
            task: Mutex::new(None),
            dispatch_join: Mutex::new(None),
            workers: Mutex::new(Vec::new()),
            jobs: JobQueue::new(),
            calls: Mutex::new(HashMap::from([("call".into(), Arc::downgrade(&call))])),
            live_calls: AtomicUsize::new(1),
        });
        // Saturate the ordinary slot while retaining the terminal reservation.
        out.try_send(vec![42]).unwrap();
        for _ in 0..32 {
            call.push_data(vec![1]).unwrap();
        }
        let (tx, rx) = std::sync::mpsc::channel();
        let waiter = call.clone();
        std::thread::spawn(move || tx.send(waiter.wait_cancel().unwrap_err().status).unwrap());
        // AppInbound.call_half_close { call_id: "call" }.
        bus.handle_inbound(b"\x1a\x06\x0a\x04call");
        assert_eq!(rx.recv_timeout(Duration::from_secs(2)).unwrap(), CANCELLED);
        let status = call.final_status().unwrap();
        assert_eq!(status.code, 8);
        assert!(call.is_ended());
        call.end(7, "late handler completion").unwrap();
        assert_eq!(out_rx.try_recv().unwrap(), vec![42]);
        assert_eq!(
            out_rx.try_recv().unwrap(),
            dynamic::app_call_reply_end("call", 8, "inbound request queue is full").unwrap()
        );
        assert!(out_rx.try_recv().is_err());
    }

    use super::*;

    #[test]
    fn disconnect_cancels_pending_inbound_handler() {
        let _guard = crate::runtime::runtime().enter();
        let origin = "http://127.0.0.1:1";
        let channel = tonic::transport::Endpoint::from_static(origin).connect_lazy();
        let client = ClientInner::new_remote(origin.into(), channel);
        let (out, _out_rx) = tokio::sync::mpsc::channel(1);
        let terminal_out = out.clone().try_reserve_owned().unwrap();
        let (dispatch_tx, _dispatch_rx) = tokio::sync::mpsc::unbounded_channel();
        let call = InboundCall::new(
            client.clone(), "call".into(), "service".into(), "method".into(),
            None, None, out.clone(), terminal_out, Box::new(|| {}),
        );
        let bus = BusInner {
            handle: AtomicU64::new(0),
            client,
            callbacks: Callbacks::default(),
            out_tx: Mutex::new(Some(out)),
            connection: Arc::new(BusConnection::default()),
            dispatch_tx,
            state: Mutex::new(ConnState::Ready),
            disconnect_reason: Mutex::new(None),
            state_cv: Condvar::new(),
            disconnect_fired: AtomicBool::new(false),
            closing: AtomicBool::new(false),
            task: Mutex::new(None),
            dispatch_join: Mutex::new(None),
            workers: Mutex::new(Vec::new()),
            jobs: JobQueue::new(),
            calls: Mutex::new(HashMap::from([("call".into(), Arc::downgrade(&call))])),
            live_calls: AtomicUsize::new(1),
        };
        call.push_end(FinalStatus::ok()).unwrap();
        let (tx, rx) = std::sync::mpsc::channel();
        let waiter = call.clone();
        std::thread::spawn(move || tx.send(waiter.wait_cancel().unwrap_err().status).unwrap());
        bus.finish_disconnect(FinalStatus::error(TRANSPORT, 0, "connection lost"));
        assert_eq!(rx.recv_timeout(Duration::from_secs(2)).unwrap(), CANCELLED);
    }
}
