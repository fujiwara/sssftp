/// The upload of one file: what the uploader (upload.go) does with the writes
/// of a client, the answers of the storage service, a connection that ends,
/// and the close.
///
/// A file is a row of blocks, 0, 1, 2, ... A write brings one block. Blocks
/// that come ahead of the others are held until the ones before them have
/// come. Blocks in a row fill a part, and a full part is sent while the next
/// one fills. A file smaller than a part is stored with one request, a
/// larger one as a multipart upload.
///
/// The uploader serves one write or the close at a time, as its mutex makes
/// it. It rests only where the code blocks: for an answer of the storage
/// service, or for a part that is on its way. Every event below is followed
/// by all that the uploader does until it rests again.
module upload {
  /// The blocks that a client can write.
  pure val BLOCKS = 6
  /// The blocks in a part.
  pure val PART = 2
  /// The parts that are sent at the same time.
  pure val SLOTS = 2
  /// The blocks that are held ahead of the others.
  pure val HELD = 2

  pure val PARTS = 1.to((BLOCKS + PART - 1) / PART)

  /// Where the uploader is. It rests in Idle, Closed and those that wait.
  /// The others are passed through within an event.
  type Pc =
    | Idle
    | Append         // a write: blocks in a row go into the part
    | Flush          // the part is full, or the file ends
    | Slot           // the part needs a slot
    | Finish         // the close
    | Failing        // the upload has failed, and is cleaned up
    | AwaitCreate    // for the answer to CreateMultipartUpload
    | AwaitSlot      // for a part to end, so that the next can be sent
    | SlotRace       // a slot is free and the context is done: Go chooses
    | AwaitPut       // for the answer to PutObject
    | AwaitParts     // for all parts to end, before the completion
    | AwaitComplete  // for the answer to CompleteMultipartUpload
    | AwaitFlight    // for all parts to end, before the abort
    | AwaitAbort     // for the answer to AbortMultipartUpload
    | Closed

  type Op = NoOp | Writing | Closing

  type Reason =
    | NoError
    | Overwrite      // a block came twice
    | OutOfOrder     // too many blocks are held
    | Gap            // the file was closed with blocks held
    | Interrupted    // the connection ended before the close
    | PartFailed     // a part was not stored
    | StorageFailed  // another request was refused
    | Canceled       // the context was done while a part waited for a slot

  type Result = Pending | Stored | Failed

  type Uploader = {
    pc: Pc,
    op: Op,
    // The block of the write that is being served.
    cur: int,
    // The blocks received in a row, from 0.
    pos: int,
    // The blocks held ahead of pos.
    held: Set[int],
    // The part that is being filled.
    part: List[int],
    // CreateMultipartUpload was answered.
    hasUpload: bool,
    // The number of the last part that was begun.
    partNum: int,
    // The parts on their way, with what they carry.
    inFlight: int -> List[int],
    // The parts that the storage service has confirmed, as they came.
    done: List[int],
    // A part was refused, and no write or close has seen it yet.
    partFailed: bool,
    // The error that every later write and the close get.
    err: Reason,
    // The connection ended while the file was open.
    lost: bool,
    // The context of the requests is done.
    canceled: bool,
    closed: bool,
    result: Result,
    // Ghosts: the blocks whose writes were accepted, and whether one was
    // accepted after the upload had failed or was closed.
    acked: Set[int],
    late: bool,
  }

  type Upload = NoUpload | Open | Completed | Aborted

  /// The storage service, for the one key of the file.
  type Storage = {
    upload: Upload,
    parts: int -> List[int],
    stored: bool,
    object: List[int],
    // The times an abort was asked for.
    aborts: int,
    // A ghost: the requests that a storage service must not get.
    misuse: Set[str],
  }

  type World = { up: Uploader, store: Storage }

  type Event =
    | Write(int)
    | Close
    | Lose           // the connection ends: the SFTP library tells the file
    | Cancel         // the context of the connection is done
    | CreateOk
    | CreateErr
    | SlotWins       // of the two in SlotRace
    | CancelWins
    | PartOk(int)
    | PartErr(int)
    | PutOk
    | PutErr
    | CompleteOk
    | CompleteErr
    | CompleteLost   // completed, but the answer was lost: the request made again is told that there is no such upload
    | AbortOk
    | AbortErr

  pure val FRESH: World = {
    up: {
      pc: Idle, op: NoOp, cur: -1, pos: 0, held: Set(), part: [], hasUpload: false, partNum: 0, inFlight: Map(), done: [],
      partFailed: false, err: NoError, lost: false, canceled: false, closed: false, result: Pending, acked: Set(), late: false,
    },
    store: { upload: NoUpload, parts: Map(), stored: false, object: [], aborts: 0, misuse: Set() },
  }

  // --- the uploader

  pure def free(u: Uploader): bool = u.inFlight.keys().size() < SLOTS

  /// The upload fails: its requests are canceled, and it is cleaned up.
  pure def fails(u: Uploader, why: Reason): Uploader = { ...u, err: why, canceled: true, pc: Failing }

  /// The cleaning up is done: the write or the close that failed returns.
  pure def ended(u: Uploader): Uploader =
    { ...u, part: [], held: Set(), op: NoOp, pc: if (u.op == Closing) Closed else Idle, result: if (u.op == Closing) Failed else u.result }

  /// The part goes on its way.
  pure def send(u: Uploader): Uploader =
    { ...u, inFlight: u.inFlight.put(u.partNum, u.part), part: [], pc: if (u.op == Closing) AwaitParts else Append }

  /// The numbers of parts in their order.
  pure def inOrder(l: List[int]): List[int] = PARTS.fold([], (sorted, n) => sorted.concat(l.select(x => x == n)))

  /// One thing that the uploader does without waiting, or nothing where it rests.
  pure def advance(u: Uploader): Uploader = match u.pc {
    | Append =>
      if (u.part.length() == PART) { ...u, pc: Flush }

      //goint:mutant a block that was held does not go into the part
      //@breaks storedIsWhole
      //@- part: u.part.append(u.pos),
      else if (u.held.contains(u.pos)) { ...u, held: u.held.exclude(Set(u.pos)), part: u.part.append(u.pos), pos: u.pos + 1 }
      else { ...u, pc: Idle, op: NoOp, acked: u.acked.union(Set(u.cur)), late: u.late or u.err != NoError or u.closed }
    | Flush =>
      if (not(u.hasUpload)) { ...u, pc: AwaitCreate }
      else { ...u, pc: Slot, partNum: u.partNum + 1 }
    | Slot =>
      if (u.canceled and free(u)) { ...u, pc: SlotRace }
      else if (u.canceled) fails(u, Canceled)

      //goint:mutant a part does not wait for a slot
      //@breaks slotsAreKept
      //@- else if (free(u)) send(u)
      //@+ else if (true) send(u)
      else if (free(u)) send(u)
      else { ...u, pc: AwaitSlot }
    | AwaitSlot =>
      if (u.canceled) fails(u, Canceled)

      //goint:mutant a part that waits for a slot does not get it
      //@breaks returns, closes
      //@- else if (free(u)) send(u)
      //@+ else if (false) send(u)
      else if (free(u)) send(u)
      else u
    | Finish =>

      //goint:mutant the close of a failed upload cleans up again
      //@breaks uploadEnds
      //@- if (u.err != NoError) { ...u, pc: Closed, op: NoOp, result: Failed }
      //@+ if (false) u
      if (u.err != NoError) { ...u, pc: Closed, op: NoOp, result: Failed }

      //goint:mutant the close does not look at a lost connection
      //@breaks lostConnectionStoresNothing
      //@- else if (u.lost) fails(u, Interrupted)
      //@+ else if (false) fails(u, Interrupted)
      else if (u.lost) fails(u, Interrupted)
      else if (u.partFailed) fails(u, PartFailed)

      //goint:mutant the close does not look for blocks that are held
      //@breaks acceptedIsStored
      //@- else if (u.held != Set()) fails(u, Gap)
      //@+ else if (false) fails(u, Gap)
      else if (u.held != Set()) fails(u, Gap)
      else if (not(u.hasUpload)) { ...u, pc: AwaitPut }
      else if (u.part.length() > 0) { ...u, pc: Flush }
      else { ...u, pc: AwaitParts }
    | AwaitParts =>

      //goint:mutant the completion does not wait for the parts
      //@breaks nothingInFlightAtTheEnd
      //@- if (u.inFlight.keys() != Set()) u
      //@+ if (false) u
      if (u.inFlight.keys() != Set()) u
      else if (u.partFailed) fails(u, PartFailed)

      //goint:mutant the parts are listed as they came
      //@breaks storageIsUsedRight
      //@- done: inOrder(u.done)
      //@+ done: u.done
      else { ...u, pc: AwaitComplete, done: inOrder(u.done) }
    | Failing => { ...u, pc: AwaitFlight }
    | AwaitFlight =>

      //goint:mutant the abort does not wait for the parts
      //@breaks storageIsUsedRight
      //@- if (u.inFlight.keys() != Set()) u
      //@+ if (false) u
      if (u.inFlight.keys() != Set()) u

      //goint:mutant a failed upload is not aborted
      //@breaks uploadEnds
      //@- else if (u.hasUpload) { ...u, pc: AwaitAbort }
      //@+ else if (false) { ...u, pc: AwaitAbort }
      else if (u.hasUpload) { ...u, pc: AwaitAbort }
      else ended(u)
    | _ => u
  }

  /// More than the uploader can do between two rests.

  //goint:mutant the uploader stops on its way
  //@breaks rests
  //@- 4 * BLOCKS + 8
  //@+ 2
  pure val STEPS = 4 * BLOCKS + 8

  /// All that the uploader does until it rests.
  pure def settle(u: Uploader): Uploader = 1.to(STEPS).fold(u, (s, _) => advance(s))

  /// A write of block b begins.
  pure def write(u: Uploader, b: int): Uploader =
    if (u.closed) u

    //goint:mutant a write does not look at the error of the upload
    //@breaks errorStays
    //@- else if (u.err != NoError) u
    //@+ else if (false) u
    else if (u.err != NoError) u
    else if (u.partFailed) fails({ ...u, op: Writing, cur: b }, PartFailed)

    //goint:mutant a block that is held can come again
    //@breaks twiceStoresNothing
    //@- or u.held.contains(b)
    else if (b < u.pos or u.held.contains(b)) fails({ ...u, op: Writing, cur: b }, Overwrite)
    else if (b > u.pos)

      //goint:mutant one block too many is held
      //@breaks heldIsLimited
      //@- u.held.size() >= HELD
      //@+ u.held.size() > HELD
      if (u.held.size() >= HELD) fails({ ...u, op: Writing, cur: b }, OutOfOrder)
      else { ...u, held: u.held.union(Set(b)), acked: u.acked.union(Set(b)) }
    else { ...u, op: Writing, cur: b, part: u.part.append(b), pos: u.pos + 1, pc: Append }

  /// The close begins. A second close does nothing.
  pure def close(u: Uploader): Uploader =
    if (u.closed) u else { ...u, closed: true, op: Closing, pc: Finish }

  // --- the storage service

  pure def misused(s: Storage, what: str): Storage = { ...s, misuse: s.misuse.union(Set(what)) }

  pure def storePart(s: Storage, n: int, body: List[int]): Storage =
    if (s.upload != Open) s.misused("a part for an upload that is not open")
    else if (s.parts.keys().contains(n)) s.misused("a part twice")
    else { ...s, parts: s.parts.put(n, body) }

  pure def storeObject(s: Storage, body: List[int]): Storage =
    if (s.stored) s.misused("the object twice") else { ...s, stored: true, object: body }

  /// The upload is completed with a list of parts.
  pure def complete(s: Storage, listed: List[int]): Storage =
    if (s.upload != Open) s.misused("the completion of an upload that is not open")
    else if (listed != inOrder(listed)) s.misused("a completion that lists the parts out of order")
    else if (listed.foldl(Set(), (seen, n) => seen.union(Set(n))) != s.parts.keys()) s.misused("a completion that does not list the parts that were stored")
    else {
      pure val whole = listed.foldl([], (body, n) => body.concat(s.parts.get(n)))
      { ...storeObject(s, whole), upload: Completed }
    }

  pure def abort(s: Storage, done: bool): Storage = {
    pure val asked = { ...s, aborts: s.aborts + 1 }
    if (s.upload != Open) asked.misused("the abort of an upload that is not open")
    else if (done) { ...asked, upload: Aborted }
    else asked
  }

  // --- the events

  pure def possible(w: World, e: Event): bool = {
    pure val u = w.up
    match e {
      // Also after the close: such a write is refused, and such a close does nothing.
      | Write(b) => u.pc == Idle or u.pc == Closed
      | Close => u.pc == Idle or u.pc == Closed
      | Lose => u.pc == Idle and not(u.closed) and not(u.lost)
      | Cancel => u.pc != Closed and not(u.canceled)
      | CreateOk => u.pc == AwaitCreate and not(u.canceled)
      | CreateErr => u.pc == AwaitCreate
      | SlotWins => u.pc == SlotRace
      | CancelWins => u.pc == SlotRace
      | PartOk(n) => u.inFlight.keys().contains(n)
      | PartErr(n) => u.inFlight.keys().contains(n)
      | PutOk => u.pc == AwaitPut and not(u.canceled)
      | PutErr => u.pc == AwaitPut
      | CompleteOk => u.pc == AwaitComplete and not(u.canceled)
      | CompleteErr => u.pc == AwaitComplete
      | CompleteLost => u.pc == AwaitComplete and not(u.canceled)
      | AbortOk => u.pc == AwaitAbort
      | AbortErr => u.pc == AwaitAbort
    }
  }

  /// The world after an event, before the uploader goes on.
  pure def happens(w: World, e: Event): World = {
    pure val u = w.up
    pure val s = w.store
    // The close ends the context of the requests, whatever its result.
    pure val stored = { ...u, pc: Closed, op: NoOp, part: [], result: Stored, canceled: true }
    match e {
      | Write(b) => { ...w, up: write(u, b) }
      | Close => { ...w, up: close(u) }
      | Lose => { ...w, up: { ...u, lost: true } }
      | Cancel => { ...w, up: { ...u, canceled: true } }
      | CreateOk => {
          up: { ...u, hasUpload: true, pc: Flush },
          store: if (s.upload != NoUpload) s.misused("a second upload") else { ...s, upload: Open },
        }
      | CreateErr => { ...w, up: fails(u, StorageFailed) }
      | SlotWins => { ...w, up: send(u) }
      | CancelWins => { ...w, up: fails(u, Canceled) }
      | PartOk(n) => {
          up: { ...u, inFlight: u.inFlight.keys().exclude(Set(n)).mapBy(k => u.inFlight.get(k)), done: u.done.append(n) },
          store: storePart(s, n, u.inFlight.get(n)),
        }
      | PartErr(n) => {
          ...w,
          up: { ...u, inFlight: u.inFlight.keys().exclude(Set(n)).mapBy(k => u.inFlight.get(k)), partFailed: true },
        }
      | PutOk => {
          up: stored,
          store: if (s.upload != NoUpload) s.misused("an object beside an upload") else storeObject(s, u.part),
        }
      | PutErr => { ...w, up: fails(u, StorageFailed) }
      | CompleteOk => { up: stored, store: complete(s, u.done) }
      | CompleteErr => { ...w, up: fails(u, StorageFailed) }
      | CompleteLost => {

          //goint:mutant a completion whose answer was lost counts as failed
          //@breaks storedIsReported
          //@- up: stored,
          //@+ up: fails(u, StorageFailed),
          up: stored,
          store: complete(s, u.done),
        }
      | AbortOk => { up: ended(u), store: abort(s, true) }
      | AbortErr => { up: ended(u), store: abort(s, false) }
    }
  }

  pure def after(w: World, e: Event): World = {
    pure val later = happens(w, e)
    { ...later, up: settle(later.up) }
  }

  pure val CLIENT: Set[Event] = Set(Close, Lose, Cancel).union(0.to(BLOCKS - 1).map(b => Write(b)))
  pure val ANSWERS: Set[Event] =
    Set(CreateOk, CreateErr, SlotWins, CancelWins, PutOk, PutErr, CompleteOk, CompleteErr, CompleteLost, AbortOk, AbortErr)
      .union(PARTS.map(n => PartOk(n))).union(PARTS.map(n => PartErr(n)))
}

/// Every order of the events.
module upload_design {
  import upload.*

  var up: Uploader
  var store: Storage
  /// Ghosts: the blocks that the client wrote while the file was open, and
  /// whether it wrote one of them twice.
  var sent: Set[int]
  var twice: bool

  action init = all { up' = FRESH.up, store' = FRESH.store, sent' = Set(), twice' = false }

  action take(e: Event): bool = {
    val later = after({ up: up, store: store }, e)
    all {
      possible({ up: up, store: store }, e),
      up' = later.up,
      store' = later.store,
      sent' = match e {
        | Write(b) => if (up.closed) sent else sent.union(Set(b))
        | _ => sent
      },
      twice' = match e {
        | Write(b) => twice or (not(up.closed) and sent.contains(b))
        | _ => twice
      },
    }
  }

  action client = {
    nondet e = CLIENT.oneOf()
    take(e)
  }

  action answer = {
    nondet e = ANSWERS.oneOf()
    take(e)
  }

  action step = any { client, answer }

  val resting = Set(Idle, AwaitCreate, AwaitSlot, SlotRace, AwaitPut, AwaitParts, AwaitComplete, AwaitFlight, AwaitAbort, Closed)

  /// The uploader rests after every event: STEPS is enough.
  invariant rests = resting.contains(up.pc)

  /// The close reports a file as stored if and only if it is.
  invariant storedIsReported = store.stored == (up.result == Stored)

  /// A stored file is the blocks that were received in a row, in their order, ...
  invariant storedIsWhole = store.stored implies store.object == range(0, up.pos)

  /// ... and has every block whose write was accepted.
  invariant acceptedIsStored = store.stored implies up.acked.forall(b => b < up.pos)

  /// A connection that ended before the close leaves no file.
  invariant lostConnectionStoresNothing = up.lost implies not(store.stored)

  /// A client that wrote a block twice gets no file: one of the two is not in it.
  invariant twiceStoresNothing = twice implies not(store.stored)

  /// Once the upload has failed or is closed, no write is accepted.
  invariant errorStays = not(up.late)

  invariant heldIsLimited = up.held.size() <= HELD

  invariant slotsAreKept = up.inFlight.keys().size() <= SLOTS

  /// The completion, the abort and the end of the close find no part on its way.
  invariant nothingInFlightAtTheEnd = Set(AwaitComplete, AwaitAbort, Closed).contains(up.pc) implies up.inFlight.keys() == Set()

  /// The storage service gets no request that it must refuse.
  invariant storageIsUsedRight = store.misuse == Set()

  /// After the close, a multipart upload is completed, or its abort was asked for, once.
  invariant uploadEnds = up.pc == Closed implies
    (store.upload == Completed and store.aborts == 0) or (store.upload != Completed and store.aborts == if (store.upload == NoUpload) 0 else 1)

  observation storesWithOneRequest = store.stored and store.upload == NoUpload
  observation storesAllBlocks = store.stored and up.pos == BLOCKS
  observation writeWaitsForASlot = up.pc == AwaitSlot and up.op == Writing
  observation closeWaitsForASlot = up.pc == AwaitSlot and up.op == Closing
  observation races = up.pc == SlotRace
  observation aborts = up.pc == Closed and store.upload == Aborted
  observation leavesAnUpload = up.pc == Closed and store.upload == Open
  observation holdsBlocks = up.held.size() == HELD

  /// Every close ends, if the storage service answers every request.
  temporal answered = weakFair(answer, (up, store, sent, twice))
  temporal closes = answered implies (up.closed leadsTo up.pc == Closed)

  /// So does every write.
  temporal returns = answered implies (up.op == Writing leadsTo up.op == NoOp)
}

/// Runs of the design, for a test of the uploader itself (upload_spec_test.go).
///
/// They leave out the race between a free slot and a context that is done:
/// Go chooses there, and a test cannot.
module upload_histories {
  import upload.*

  var up: Uploader
  var store: Storage
  /// The event of the last step.
  var did: Event
  /// The histories have a step for each value of this.
  var kind: Kind

  type Kind = {
    event: str,
    // For a write: where its block is.
    block: str,
    // Before the event.
    from: Pc,
    wasClosed: bool,
    // After it.
    pc: Pc,
    op: Op,
    err: Reason,
    upload: Upload,
    held: int,
    inFlight: int,
    done: int,
    // The parts were confirmed in their order.
    ordered: bool,
    lost: bool,
    canceled: bool,
  }

  pure def name(e: Event): str = match e {
    | Write(_) => "Write"
    | Close => "Close"
    | Lose => "Lose"
    | Cancel => "Cancel"
    | CreateOk => "CreateOk"
    | CreateErr => "CreateErr"
    | SlotWins => "SlotWins"
    | CancelWins => "CancelWins"
    | PartOk(_) => "PartOk"
    | PartErr(_) => "PartErr"
    | PutOk => "PutOk"
    | PutErr => "PutErr"
    | CompleteOk => "CompleteOk"
    | CompleteErr => "CompleteErr"
    | CompleteLost => "CompleteLost"
    | AbortOk => "AbortOk"
    | AbortErr => "AbortErr"
  }

  pure def kindOf(before: World, e: Event, w: World): Kind = {
    event: name(e),
    block: match e {
      | Write(b) =>
        if (b < before.up.pos) "written" else if (b == before.up.pos) "next" else if (before.up.held.contains(b)) "held" else "ahead"
      | _ => ""
    },
    from: before.up.pc, wasClosed: before.up.closed,
    pc: w.up.pc, op: w.up.op, err: w.up.err, upload: w.store.upload,
    held: w.up.held.size(), inFlight: w.up.inFlight.keys().size(), done: w.up.done.length(), ordered: w.up.done == inOrder(w.up.done),
    lost: w.up.lost, canceled: w.up.canceled,
  }

  /// The event of the first state is none: no step led to it.
  action historyInit = all { up' = FRESH.up, store' = FRESH.store, did' = Close, kind' = kindOf(FRESH, Close, FRESH) }

  action historyStep = {
    nondet e = CLIENT.union(ANSWERS).oneOf()
    val later = after({ up: up, store: store }, e)
    all {
      possible({ up: up, store: store }, e),
      later.up.pc != SlotRace,
      up' = later.up,
      store' = later.store,
      did' = e,
      kind' = kindOf({ up: up, store: store }, e, later),
    }
  }
}

/// The sizes of the design, for the test.
module upload_sizes {
  import upload.*

  pure val cases = { part: PART, slots: SLOTS, held: HELD }
}
