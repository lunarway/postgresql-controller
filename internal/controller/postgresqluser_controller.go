/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresqlv1alpha1 "go.lunarway.com/postgresql-controller/api/v1alpha1"
	"go.lunarway.com/postgresql-controller/pkg/grants"
	"go.lunarway.com/postgresql-controller/pkg/iam"
)

// PostgreSQLUserReconciler reconciles a PostgreSQLUser object
type PostgreSQLUserReconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme

	Granter       grants.Granter
	EnsureIAMUser func(client *iam.Client, logger logr.Logger, config iam.EnsureUserConfig, username, rolename string) error
	RemoveIAMUser func(client *iam.Client, awsLoginRoles []string, username string) error

	RolePrefix         string
	AWSPolicyName      string
	AWSRegion          string
	AWSAccountID       string
	AWSProfile         string
	AWSAccessKeyID     string
	AWSSecretAccessKey string
	IAMPolicyPrefix    string
	AWSLoginRoles      []string
}

const (
	userFinalizer                    = "postgresqluser.lunar.tech/finalizer"
	userNameField                    = "spec.name"
	userGrantHostsAnnotation         = "postgresql.lunar.tech/grant-hosts"
	userGrantHostsCompleteAnnotation = "postgresql.lunar.tech/grant-hosts-complete"
)

//+kubebuilder:rbac:groups=postgresql.lunar.tech,resources=postgresqlusers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=postgresql.lunar.tech,resources=postgresqlusers/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=postgresql.lunar.tech,resources=postgresqlusers/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=secrets;configmaps,verbs=get;list

func (r *PostgreSQLUserReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reqLogger := log.FromContext(ctx)

	requestID, err := uuid.NewRandom()
	if err != nil {
		reqLogger.Error(err, "Failed to pick a request ID. Continuing without")
	}
	reqLogger = reqLogger.WithValues("requestId", requestID.String())
	reqLogger.V(1).Info("Reconciling PostgreSQLUSer")

	result, err := r.reconcile(ctx, reqLogger, req)
	if err != nil {
		reqLogger.Error(err, "Failed to reconcile PostgreSQLUser object")
	}
	return result, err
}

// SetupWithManager sets up the controller with the Manager.
func (r *PostgreSQLUserReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &postgresqlv1alpha1.PostgreSQLUser{}, userNameField, indexUserName); err != nil {
		return fmt.Errorf("index PostgreSQLUser names: %w", err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&postgresqlv1alpha1.PostgreSQLUser{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}). //explicitly set to 1 (which is also the default) because our reconciliation process is not necessarily concurrency safe.
		Complete(r)
}

func indexUserName(object client.Object) []string {
	return []string{object.(*postgresqlv1alpha1.PostgreSQLUser).Spec.Name}
}

func inList(haystack []string, needle string) bool {
	for _, item := range haystack {
		if item == needle {
			return true
		}
	}
	return false
}

func (r *PostgreSQLUserReconciler) reconcile(ctx context.Context, reqLogger logr.Logger, request reconcile.Request) (ctrl.Result, error) {
	// Fetch the PostgreSQLUser instance
	user := &postgresqlv1alpha1.PostgreSQLUser{}
	err := r.Client.Get(ctx, request.NamespacedName, user)
	if err != nil {
		if errors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			reqLogger.Info("Object not found")
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return ctrl.Result{}, err
	}

	deleting := !user.DeletionTimestamp.IsZero()
	if !inList(user.Finalizers, userFinalizer) {
		if deleting {
			return ctrl.Result{}, nil
		}
		controllerutil.AddFinalizer(user, userFinalizer)
		if user.Annotations == nil {
			user.Annotations = make(map[string]string)
		}
		user.Annotations[userGrantHostsCompleteAnnotation] = "true"
		if err := r.Update(ctx, user); err != nil {
			return ctrl.Result{}, err
		}
		return requeueResult(), nil
	}

	// The login is shared by all resources with this name, even across
	// namespaces. A resource contributes grants once it has a finalizer.
	var users postgresqlv1alpha1.PostgreSQLUserList
	if err := r.List(ctx, &users, client.MatchingFields{userNameField: user.Spec.Name}); err != nil {
		return ctrl.Result{}, fmt.Errorf("list resources for PostgreSQL user %q: %w", user.Spec.Name, err)
	}
	var declarations []grants.UserDeclaration
	hasActiveUser := false
	for i := range users.Items {
		declaration := &users.Items[i]
		hasActiveUser = hasActiveUser || declaration.DeletionTimestamp.IsZero()
		if inList(declaration.Finalizers, userFinalizer) {
			declarations = append(declarations, grants.UserDeclaration{
				User:               declaration,
				GrantHosts:         strings.Fields(declaration.Annotations[userGrantHostsAnnotation]),
				GrantHostsComplete: declaration.Annotations[userGrantHostsCompleteAnnotation] == "true",
			})
		}
	}

	roleName := strings.ReplaceAll(user.Spec.Name, ".", "_")
	reqLogger = reqLogger.WithValues("user", user.Spec.Name, "rolePrefix", r.RolePrefix)

	awsConfig := &aws.Config{
		Region:      aws.String(r.AWSRegion),
		Credentials: r.getCredentials(),
	}

	// Initialize session to AWS
	session, err := session.NewSession(awsConfig)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("session initialization for region %s: %w", r.AWSRegion, err)
	}

	iamClient := iam.NewClient(session, reqLogger, r.AWSAccountID, r.IAMPolicyPrefix)
	if deleting && !hasActiveUser {
		if err := r.RemoveIAMUser(iamClient, r.AWSLoginRoles, user.Spec.Name); err != nil {
			return ctrl.Result{}, err
		}
	}

	granterErr := r.Granter.SyncUsers(ctx, reqLogger, r.RolePrefix+roleName, declarations, func(declaration *postgresqlv1alpha1.PostgreSQLUser, hosts []string) error {
		updated := declaration.DeepCopy()
		if updated.Annotations == nil {
			updated.Annotations = make(map[string]string)
		}
		updated.Annotations[userGrantHostsAnnotation] = strings.Join(hosts, " ")
		return r.Patch(ctx, updated, client.MergeFromWithOptions(declaration, client.MergeFromWithOptimisticLock{}))
	})
	if deleting {
		if granterErr != nil {
			return ctrl.Result{}, granterErr
		}
		controllerutil.RemoveFinalizer(user, userFinalizer)
		if err := r.Update(ctx, user); err != nil {
			return ctrl.Result{}, err
		}
		reqLogger.Info("Successfully finalized PostgreSQLUser")
		return ctrl.Result{}, nil
	}

	// Ensure the IAM policy even when PostgreSQL reconciliation fails.
	awsPolicyErr := r.EnsureIAMUser(iamClient, reqLogger, iam.EnsureUserConfig{
		PolicyBaseName:    r.AWSPolicyName,
		Region:            r.AWSRegion,
		AccountID:         r.AWSAccountID,
		MaxUsersPerPolicy: 30,
		RolePrefix:        r.RolePrefix,
		AWSLoginRoles:     r.AWSLoginRoles,
	}, user.Spec.Name, roleName)

	if granterErr != nil || awsPolicyErr != nil {
		return ctrl.Result{}, fmt.Errorf("grantErr: %v, awsPolicyErr: %v", granterErr, awsPolicyErr)
	}

	return ctrl.Result{}, nil
}

func (r *PostgreSQLUserReconciler) getCredentials() *credentials.Credentials {
	var awsCredentials *credentials.Credentials
	if len(r.AWSProfile) != 0 {
		awsCredentials = credentials.NewSharedCredentials("", r.AWSProfile)
	} else {
		awsCredentials = credentials.NewStaticCredentials(r.AWSAccessKeyID, r.AWSSecretAccessKey, "")
	}
	return awsCredentials
}

func requeueResult() ctrl.Result {
	return ctrl.Result{Requeue: true}
}
