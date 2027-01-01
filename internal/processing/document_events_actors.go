package processing

import (
	"fmt"
	"net/mail"
	"regexp"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/peoplestore"
)

type metadataActorClaim struct {
	fieldKey string
	actor    document.DocumentEventActorV1
}

func metadataActorsForField(field document.SourceMetadataFieldV1) ([]metadataActorClaim, error) {
	actors := make([]metadataActorClaim, 0)
	if isActorList(field) {
		role := document.EventRole("author")
		if field.Key == "calendar.attendees" {
			role = "attendee"
		} else if field.Namespace == "calendar" {
			role = "organizer"
		}
		for index, value := range field.Value.Strings {
			if len(value) > document.MaxDocumentEventActorClaimBytes {
				return nil, fmt.Errorf("metadata actor claim exceeds %d bytes: %w",
					document.MaxDocumentEventActorClaimBytes, peoplestore.ErrDocumentEventEvidenceUnavailable)
			}
			kind, keyed, name, address := "name_alias", value, value, ""
			// Only the calendar reader writes addresses into these lists.
			if field.Namespace == "calendar" {
				if parsed, err := mail.ParseAddress(value); err == nil {
					kind, keyed, name, address = "email", parsed.Address, parsed.Name, parsed.Address
				}
			}
			key, err := document.ActorKeyV1(kind, keyed)
			if err != nil {
				continue
			}
			actors = append(actors, metadataActorClaim{fieldKey: field.Key, actor: document.DocumentEventActorV1{
				ActorKey: key, Address: address, Claim: value, DisplayName: name, Ordinal: index,
				Role: role, Sensitive: field.Sensitive,
			}})
		}
		return actors, nil
	}
	role, ok := metadataEmailActorRole(field.Key)
	if !ok || field.Value.Kind != document.SourceMetadataString || field.Value.String == nil {
		return actors, nil
	}
	if len(*field.Value.String) > document.MaxDocumentEventActorClaimBytes {
		return nil, fmt.Errorf("metadata actor claim exceeds %d bytes: %w",
			document.MaxDocumentEventActorClaimBytes, peoplestore.ErrDocumentEventEvidenceUnavailable)
	}
	for index, address := range metadataAddresses(*field.Value.String) {
		key, keyErr := document.ActorKeyV1("email", address.Address)
		if keyErr != nil {
			continue
		}
		actors = append(actors, metadataActorClaim{fieldKey: field.Key, actor: document.DocumentEventActorV1{
			ActorKey: key, Address: address.Address, Claim: *field.Value.String,
			DisplayName: address.Name, Ordinal: index, Role: role,
			Sensitive: field.Sensitive || field.Key == "email.bcc",
		}})
	}
	return actors, nil
}

func isActorList(field document.SourceMetadataFieldV1) bool {
	return (field.Key == "creators" || field.Key == "calendar.attendees") &&
		field.Value.Kind == document.SourceMetadataStringList
}

// metadataAddresses reads an address header. Older mail programs and company
// exports write lines that are not valid as a whole, so it then reads each
// entry alone and keeps those with a clear address. It never takes an address
// from inside a quoted name or a comment, and takes nothing from a line where
// one of these does not end.
func metadataAddresses(line string) []*mail.Address {
	if addresses, err := mail.ParseAddressList(line); err == nil {
		return addresses
	}
	var addresses []*mail.Address
	start, open, end, angles, depth, quoted := 0, 0, 0, 0, 0, false
	addEntry := func(stop int) {
		if address, err := mail.ParseAddress(line[start:stop]); err == nil {
			addresses = append(addresses, address)
		} else if angles == 1 && end > open {
			// "ada@example.test <ada@example.test>" and the like: the part in
			// angle brackets is clear even though the name before it is not.
			if address, err := mail.ParseAddress(line[open : end+1]); err == nil {
				address.Name = strings.TrimSpace(line[start:open])
				addresses = append(addresses, address)
			}
		}
		start, open, end, angles = stop+1, 0, 0, 0
	}
	for index := 0; index < len(line); index++ {
		switch char := line[index]; {
		case char == '\\' && (quoted || depth > 0):
			index++
		case char == '"' && depth == 0:
			quoted = !quoted
		case quoted:
		case char == '(':
			depth++
		case char == ')' && depth > 0:
			depth--
		case depth > 0:
		case char == '<':
			open = index
			angles++
		case char == '>':
			end = index
		case char == ',' || char == ';':
			addEntry(index)
		}
	}
	if quoted || depth > 0 {
		return nil
	}
	addEntry(len(line))
	return addresses
}

// viaSender matches the name that a mailing list or service writes when it puts
// its own address in From, as in "'Ada' via Team <team@lists.example>".
var viaSender = regexp.MustCompile(`^(.+?)\s+\(?via\s+\S`)

// resolveListSenders gives such a message back to its author. The address is
// the one that Google Groups keeps in X-Original-Sender. Without it only the
// name is known, because From holds the address that all authors share.
func resolveListSenders(actors []metadataActorClaim, fields []document.SourceMetadataFieldV1) {
	for index := range actors {
		actor := &actors[index].actor
		match := viaSender.FindStringSubmatch(actor.DisplayName)
		if actor.Role != "sender" || match == nil {
			continue
		}
		name := strings.Trim(match[1], `'" `)
		kind, value, address := "name_alias", name, ""
		for _, field := range fields {
			if field.Key != "email.original_sender" || field.Value.String == nil {
				continue
			}
			original, err := mail.ParseAddress(*field.Value.String)
			if err == nil && !strings.EqualFold(original.Address, actor.Address) {
				kind, value, address = "email", original.Address, original.Address
			}
		}
		if key, err := document.ActorKeyV1(kind, value); err == nil {
			actor.ActorKey, actor.Address, actor.DisplayName = key, address, name
		}
	}
}

func metadataEmailActorRole(key string) (document.EventRole, bool) {
	switch key {
	case "email.from":
		return "sender", true
	case "email.to":
		return "recipient", true
	case "email.cc":
		return "copied", true
	case "email.bcc":
		return "blind_copy", true
	default:
		return "", false
	}
}

func attachMetadataActors(events []document.DocumentEventV1, actors []metadataActorClaim) {
	for _, claim := range actors {
		target := 0
		if strings.HasPrefix(claim.fieldKey, "email.") {
			for index := range events {
				if events[index].DateKind == "sent" && actorEvidenceMatchesEvent(claim.actor, events[index]) {
					target = index
					break
				}
			}
		} else {
			for index := range events {
				if actorEvidenceMatchesEvent(claim.actor, events[index]) {
					target = index
					break
				}
			}
		}
		events[target].Actors = append(events[target].Actors, claim.actor)
	}
}

func actorEvidenceMatchesEvent(actor document.DocumentEventActorV1, event document.DocumentEventV1) bool {
	return actor.EvidenceKind == event.EvidenceKind && actor.EvidenceID == event.EvidenceID
}
