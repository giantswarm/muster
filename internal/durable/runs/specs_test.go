package runs

import "strings"

// specA calls two tools in STARTING, then waits on the task's check.
const specA = `
mode: live
start: STARTING
escalate: ESCALATED
states:
  STARTING:
    steps:
      - call: fixture.mark
        args: { subject: "${ subject }" }
      - id: task
        call: fixture.start
        args: { subject: "${ subject }" }
    transitions:
      - to: WAITING
  WAITING:
    steps:
      - id: check
        waitUntil: "check.status == 'done'"
        observe: fixture.check
        args: { handle: "${ task.handle }" }
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    transitions:
      - end: escalated
`

// specS8 is specA with one call in STARTING.
var specS8 = strings.Replace(specA, `      - call: fixture.mark
        args: { subject: "${ subject }" }
`, "", 1)

// specC waits on the subject's check and writes a notice when it escalates.
const specC = `
mode: live
start: WAITING
escalate: ESCALATED
states:
  WAITING:
    steps:
      - id: check
        waitUntil: "check.status == 'done'"
        observe: fixture.check
        args: { subject: "${ subject }" }
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    steps:
      - call: fixture.notify
        args: { subject: "${ subject }", text: "${ run.escalation.reason }" }
    transitions:
      - end: escalated
`

// specD waits on the subject's check for a day; renamed moves WAITING to
// CHECKING.
const specD = `
mode: live
start: WAITING
escalate: ESCALATED
states:
  WAITING:
    steps:
      - id: check
        waitUntil: "check.status == 'done'"
        observe: fixture.check
        args: { subject: "${ subject }" }
        deadline: 1d
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    transitions:
      - end: escalated
`

func renamed(migrate string) string {
	return strings.ReplaceAll(specD, "WAITING", "CHECKING") + migrate
}
