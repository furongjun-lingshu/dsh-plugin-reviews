package member

import "testing"

const claimP = "me/plugins/p/claim"
const queue = "admin/plugin-ownerships"
const applyPath = "me/roles/applications"
const adminPath = "admin/role-applications"
const developer = `{"roleType":"developer","note":" test "}`

func TestOwnershipAndReviews(t *testing.T) {
	f := setup(t)
	check(t, f.call("bob", "POST", claimP, `{"note":"proof"}`, 201)["autoVerified"], false)
	f.call("bob", "POST", claimP, `{}`, 409)
	claim := first(f.call("admin", "GET", queue+"?status=unknown", "", 200), "items")
	check(t, claim["claimedNote"], "proof")
	check(t, claim["userNickname"], "bob")
	id := claim["ownershipId"].(string)
	path := queue + "/" + id
	f.call("alice", "POST", path, `{"decision":"verify"}`, 403)
	f.call("admin", "POST", path, `{"decision":"reject"}`, 400)
	f.call("admin", "POST", path, `{"decision":"reject","note":" 补充说明 "}`, 200)
	mine := first(f.call("bob", "GET", "me/plugins", "", 200), "plugins")
	check(t, mine["reviewNote"], "补充说明")
	if _, ok := mine["claimedNote"]; ok {
		t.Fatal("admin-only field returned")
	}
	f.call("admin", "POST", path, `{"decision":"verify"}`, 409)
	f.call("bob", "POST", claimP, `{}`, 201)
	f.call("admin", "POST", path, `{"decision":"verify"}`, 200)
	f.call("alice", "POST", claimP, `{}`, 409)
	data := f.call("bob", "GET", "me/notifications", "", 200)
	check(t, data["unreadCount"], float64(2))
	check(t, first(data, "items")["href"], "/me/my-plugins")
	check(t, f.call("alice", "POST", "me/plugins/q/claim", `{}`, 201)["autoVerified"], true)
	f.call("bob", "POST", "me/plugins/q/claim", `{}`, 201)
	other := first(f.call("admin", "GET", queue, "", 200), "items")["ownershipId"].(string)
	f.call("admin", "POST", queue+"/"+other, `{"decision":"verify"}`, 409)
}

func TestApplicationLifecycle(t *testing.T) {
	f := setup(t)
	for range 4 {
		f.call("alice", "POST", applyPath, developer, 400)
	}
	f.call("alice", "POST", claimP, `{}`, 201)
	data := f.call("alice", "POST", applyPath, developer, 201)
	check(t, data["note"], "test")
	check(t, data["evidence"].(M)["verifiedPluginCount"], float64(1))
	id := data["id"].(string)
	f.call("alice", "POST", applyPath, developer, 409)
	f.call("bob", "DELETE", applyPath+"/"+id, "", 404)
	action := func() M { return f.call("alice", "GET", "me/roles", "", 200)["panel"].(M)["actions"].([]any)[1].(M) }
	check(t, action()["state"], "pending")
	check(t, f.call("alice", "DELETE", applyPath+"/"+id, "", 200)["status"], "withdrawn")
	check(t, action()["state"], "eligible")
	id = f.call("alice", "POST", applyPath, developer, 201)["id"].(string)
	check(t, first(f.call("admin", "GET", adminPath+"?status=invalid", "", 200), "items")["id"], id)
	f.call("admin", "POST", adminPath+"/"+id, `{"decision":"reject","note":" "}`, 400)
	f.call("admin", "POST", adminPath+"/"+id, `{"decision":"reject","note":"不足"}`, 200)
	f.call("alice", "DELETE", applyPath+"/"+id, "", 409)
	check(t, f.call("alice", "POST", applyPath, developer, 429)["context"].(M)["retryAfterDays"], float64(30))
	check(t, action()["state"], "cooldown")
	check(t, action()["rejectionNote"], "不足")
	f.sql(`INSERT INTO configuration_revisions(id,revision_number,definition_version,effective_snapshot,changes,reason,created_at) VALUES('cfg',1,1,'{}','{}','test',1);
 INSERT INTO site_settings(key,value,changed_in_revision_id,updated_at) VALUES('roles.application_cooldown_days','0','cfg',1);
 INSERT INTO user_roles(id,user_id,role_type,status,granted_at,revoked_by,revoked_at) VALUES('old','alice','developer','revoked',1,'admin',2)`)
	id = f.call("alice", "POST", applyPath, developer, 201)["id"].(string)
	check(t, f.call("alice", "POST", applyPath, developer, 429)["context"].(M)["limit"], float64(3))
	f.call("admin", "POST", adminPath+"/"+id, `{"decision":"approve"}`, 200)
	f.call("admin", "POST", adminPath+"/"+id, `{"decision":"approve"}`, 409)
	check(t, action()["state"], "held")
	f.call("alice", "GET", adminPath, "", 403)
	check(t, len(f.call("admin", "GET", adminPath+"?status=all", "", 200)["items"].([]any)), 3)
	check(t, f.call("alice", "GET", "me/notifications", "", 200)["unreadCount"], float64(2))
	f.sql(`INSERT INTO site_settings(key,value,changed_in_revision_id,updated_at) VALUES('roles.enabled','false','cfg',2)`)
	f.call("", "GET", "me/roles", "", 404)
	f.call("alice", "POST", applyPath, developer, 404)
	f.call("alice", "DELETE", applyPath+"/"+id, "", 404)
	f.call("admin", "GET", adminPath, "", 200)
}

func TestReviewerSnapshotAndReviewRollback(t *testing.T) {
	f := setup(t)
	f.sql(`BEGIN;INSERT INTO content_entities(id,content_type,author_id,review_id,created_at) VALUES('review','review','bob','review',1);
 INSERT INTO reviews(id,plugin_id) VALUES('review','p');COMMIT;`)
	const reviewer = `{"roleType":"reviewer"}`
	f.call("bob", "POST", applyPath, reviewer, 400)
	f.sql(`INSERT INTO review_revisions(id,review_id,revision_number,plugin_id,title,body_markdown,plugin_version,dsh_version,submitted_at) VALUES('rev','review',1,'p','标题','正文','{}','{}',1);
 UPDATE reviews SET published_revision_id='rev' WHERE id='review'`)
	id := f.call("bob", "POST", applyPath, reviewer, 201)["id"].(string)
	f.sql(`UPDATE content_entities SET withdrawn_at=2,withdrawal_reason='test',visibility_control_version=1 WHERE id='review';
 CREATE TRIGGER fail_grant BEFORE INSERT ON user_roles BEGIN SELECT RAISE(ABORT,'simulated grant failure');END;`)
	check(t, first(f.call("bob", "GET", "me/roles", "", 200), "applications")["eligible"], false)
	f.call("admin", "POST", adminPath+"/"+id, `{"decision":"approve"}`, 500)
	item := first(f.call("admin", "GET", adminPath, "", 200), "items")
	check(t, item["status"], "pending")
	check(t, item["evidence"].(M)["reviewCount"], float64(1))
	check(t, f.call("bob", "GET", "me/notifications", "", 200)["unreadCount"], float64(0))
}
